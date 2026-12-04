// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package aws

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	"github.com/aws/aws-sdk-go-v2/service/kinesis"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/DataDog/dd-trace-go/contrib/aws/aws-sdk-go-v2/v2/internal"
	eventBridgeTracer "github.com/DataDog/dd-trace-go/contrib/aws/aws-sdk-go-v2/v2/internal/eventbridge"
	kinesisTracer "github.com/DataDog/dd-trace-go/contrib/aws/aws-sdk-go-v2/v2/internal/kinesis"
	sfnTracer "github.com/DataDog/dd-trace-go/contrib/aws/aws-sdk-go-v2/v2/internal/sfn"
	snsTracer "github.com/DataDog/dd-trace-go/contrib/aws/aws-sdk-go-v2/v2/internal/sns"
	"github.com/DataDog/dd-trace-go/contrib/aws/aws-sdk-go-v2/v2/internal/spanpointers"
	sqsTracer "github.com/DataDog/dd-trace-go/contrib/aws/aws-sdk-go-v2/v2/internal/sqs"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"
)

const componentName = "aws/aws-sdk-go-v2/aws"

var instr = internal.Instr

var tagMapPool = sync.Pool{
	New: func() interface{} {
		return make(map[string]string, 2)
	},
}

type spanTimestampKey struct{}

func prepConfig(opts ...Option) *config {
	cfg := &config{}

	defaults(cfg)
	for _, opt := range opts {
		opt.apply(cfg)
	}

	return cfg
}

func newTraceMiddleware(cfg *config, autoInstrumented bool) traceMiddleware {
	return traceMiddleware{
		cfg:              cfg,
		sqs:              sqsTracer.NewEnricher(cfg.injectSQS, cfg.dataStreamsEnabled),
		sns:              snsTracer.NewEnricher(cfg.injectSNS),
		kinesis:          kinesisTracer.NewEnricher(cfg.injectKinesis),
		eventBridge:      eventBridgeTracer.NewEnricher(cfg.injectEventBridge),
		sfn:              sfnTracer.NewEnricher(cfg.injectSFN),
		autoInstrumented: autoInstrumented,
	}
}

func appendMiddleware(cfg *config, apiOptions *[]func(*middleware.Stack) error) {
	tm := newTraceMiddleware(cfg, false)
	*apiOptions = append(*apiOptions, tm.initTraceMiddleware, tm.startTraceMiddleware, tm.deserializeTraceMiddleware)
}

// AppendMiddleware takes the aws.Config and adds the Datadog tracing middleware into the APIOptions middleware stack.
// A request that gets the middleware more than once is traced once, with the options of the first AppendMiddleware
// call.
//
// To instrument an aws.Config that isn't directly accessible (e.g. it is built by
// (github.com/aws/aws-sdk-go-v2/config).LoadDefaultConfig), use
// (github.com/DataDog/dd-trace-go/contrib/aws/aws-sdk-go-v2/v2/aws/awsconfig).WithDataDogTracer instead.
// See https://aws.github.io/aws-sdk-go-v2/docs/middleware for more information.
func AppendMiddleware(awsCfg *aws.Config, opts ...Option) {
	appendMiddleware(prepConfig(opts...), &awsCfg.APIOptions)
}

// APIOptionsWithTracing returns a copy of apiOptions with the Datadog tracing
// middleware added, with the default options. It is meant for compile-time
// instrumentation (Orchestrion and otelc), which calls it for every aws.Config
// the application builds and for the API options config.LoadDefaultConfig reads
// from its options. Applications should use AppendMiddleware or
// awsconfig.WithDataDogTracer instead.
//
// When the application also adds the middleware with AppendMiddleware or
// awsconfig.WithDataDogTracer, before or after this call, each request is
// traced once, with the options passed there.
func APIOptionsWithTracing(apiOptions []func(*middleware.Stack) error) []func(*middleware.Stack) error {
	tm := newTraceMiddleware(prepConfig(), true)
	return append(slices.Clip(apiOptions), tm.initTraceMiddleware, tm.startTraceMiddleware, tm.deserializeTraceMiddleware)
}

// enricher adds the Datadog trace context and the Data Streams checkpoint to the request of one AWS service.
type enricher interface {
	EnrichOperation(ctx context.Context, span *tracer.Span, in middleware.InitializeInput, operation string)
}

type traceMiddleware struct {
	cfg         *config
	sqs         *sqsTracer.Enricher
	sns         enricher
	kinesis     enricher
	eventBridge enricher
	sfn         enricher
	// autoInstrumented is set for the middleware that compile-time
	// instrumentation adds through APIOptionsWithTracing. A middleware the
	// application adds replaces it.
	autoInstrumented bool
}

const (
	initTraceMiddlewareID        = "InitTraceMiddleware"
	startTraceMiddlewareID       = "StartTraceMiddleware"
	deserializeTraceMiddlewareID = "DeserializeTraceMiddleware"
)

func (mw *traceMiddleware) initTraceMiddleware(stack *middleware.Stack) error {
	if existing, ok := stack.Initialize.Get(initTraceMiddlewareID); ok {
		if _, ours := existing.(*initMiddleware); ours {
			return nil
		}
	}
	return stack.Initialize.Add(&initMiddleware{middleware.InitializeMiddlewareFunc(initTraceMiddlewareID, func(
		ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler,
	) (
		out middleware.InitializeOutput, metadata middleware.Metadata, err error,
	) {
		// Bind the timestamp to the context so that we can use it when we have enough information to start the trace.
		ctx = context.WithValue(ctx, spanTimestampKey{}, time.Now())
		return next.HandleInitialize(ctx, in)
	})}, middleware.Before)
}

// initMiddleware and deserializeMiddleware mark the middleware this package
// adds, so a stack that already has one of ours skips adding it again, while a
// foreign middleware with the same ID still fails to add.
type initMiddleware struct {
	middleware.InitializeMiddleware
}

type deserializeMiddleware struct {
	middleware.DeserializeMiddleware
}

func (mw *traceMiddleware) startTraceMiddleware(stack *middleware.Stack) error {
	return mw.addStart(stack, func(
		ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler,
	) (
		out middleware.InitializeOutput, metadata middleware.Metadata, err error,
	) {
		operation := awsmiddleware.GetOperationName(ctx)
		serviceID := awsmiddleware.GetServiceID(ctx)
		region := awsmiddleware.GetRegion(ctx)
		partition := awsmiddleware.GetPartitionID(ctx)

		// if partition ID isn't set, derive partition from region
		if partition == "" {
			partition = awsPartition(region)
		}

		opts := []tracer.StartSpanOption{
			tracer.SpanType(ext.SpanTypeHTTP),
			serviceNameWithSource(mw.cfg, serviceID),
			tracer.ResourceName(fmt.Sprintf("%s.%s", serviceID, operation)),
			tracer.Tag(ext.AWSRegionLegacy, region),
			tracer.Tag(ext.AWSRegion, region),
			tracer.Tag(ext.AWSPartition, partition),
			tracer.Tag(ext.AWSOperation, operation),
			tracer.Tag(ext.AWSServiceLegacy, serviceID),
			tracer.Tag(ext.AWSService, serviceID),
			tracer.StartTime(ctx.Value(spanTimestampKey{}).(time.Time)),
			tracer.Tag(ext.Component, componentName),
			tracer.Tag(ext.SpanKind, ext.SpanKindClient),
		}
		resourceTags, ok := resourceTagsFromParams(in, serviceID, region, partition)
		if !ok {
			instr.Logger().Debug("attempted to extract resourceTagsFromParams of an unsupported AWS service: %s", serviceID)
		} else {
			for k, v := range resourceTags {
				if v != "" {
					opts = append(opts, tracer.Tag(k, v))
				}
				delete(resourceTags, k)
			}
			tagMapPool.Put(resourceTags)
		}

		if !math.IsNaN(mw.cfg.analyticsRate) {
			opts = append(opts, tracer.Tag(ext.EventSampleRate, mw.cfg.analyticsRate))
		}
		span, spanctx := tracer.StartSpanFromContext(ctx, spanName(serviceID, operation), opts...)

		// Inject trace context
		switch serviceID {
		case "SQS":
			in = mw.sqs.EnrichOperation(spanctx, span, in, operation)
		case "SNS":
			mw.sns.EnrichOperation(spanctx, span, in, operation)
		case "Kinesis":
			mw.kinesis.EnrichOperation(spanctx, span, in, operation)
		case "EventBridge":
			mw.eventBridge.EnrichOperation(spanctx, span, in, operation)
		case "SFN":
			mw.sfn.EnrichOperation(spanctx, span, in, operation)
		case "DynamoDB":
			spanctx = spanpointers.SetDynamoDbParamsOnContext(spanctx, in.Parameters)
		}

		// Handle initialize and continue through the middleware chain.
		out, metadata, err = next.HandleInitialize(spanctx, in)
		if err != nil && (mw.cfg.errCheck == nil || mw.cfg.errCheck(err)) {
			span.SetTag(ext.Error, err)
		}
		if err == nil && serviceID == "SQS" {
			mw.sqs.EnrichResponse(in, out, operation)
		}
		span.Finish()

		return out, metadata, err
	})
}

type initializeFunc = func(context.Context, middleware.InitializeInput, middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error)

// startMiddleware is the middleware that starts the span. It records who added
// it, so a stack that gets the middleware twice can keep the right one.
type startMiddleware struct {
	fn               initializeFunc
	autoInstrumented bool
}

func (*startMiddleware) ID() string { return startTraceMiddlewareID }

func (m *startMiddleware) HandleInitialize(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
	return m.fn(ctx, in, next)
}

// addStart adds the middleware that starts the span, unless the stack already
// has one. One added by AppendMiddleware replaces one added by
// APIOptionsWithTracing, so the options the application passed win.
func (mw *traceMiddleware) addStart(stack *middleware.Stack, fn initializeFunc) error {
	start := &startMiddleware{fn: fn, autoInstrumented: mw.autoInstrumented}
	if existing, ok := stack.Initialize.Get(startTraceMiddlewareID); ok {
		if prev, ours := existing.(*startMiddleware); ours {
			if prev.autoInstrumented && !start.autoInstrumented {
				_, err := stack.Initialize.Swap(startTraceMiddlewareID, start)
				return err
			}
			return nil
		}
	}
	return stack.Initialize.Add(start, middleware.After)
}

func awsPartition(region string) string {
	var partition string
	switch {
	case strings.HasPrefix(region, "cn-"):
		partition = "aws-cn"
	case strings.HasPrefix(region, "us-gov-"):
		partition = "aws-us-gov"
	default:
		partition = "aws"
	}

	return partition
}

func resourceTagsFromParams(requestInput middleware.InitializeInput, awsService string, region string, partition string) (map[string]string, bool) {
	tags := tagMapPool.Get().(map[string]string)

	switch awsService {
	case "SQS":
		if url := queueURL(requestInput); url != "" {
			queueName, arn := extractSQSMetadata(url, region, partition)
			tags[ext.SQSQueueName] = queueName
			tags[ext.CloudResourceID] = arn
			tags[ext.SQSQueueURL] = url
		}
	case "S3":
		tags[ext.S3BucketName] = bucketName(requestInput)
	case "SNS":
		k, v := destinationTagValue(requestInput)
		tags[k] = v
		tags[ext.SNSTopicARN] = topicARN(requestInput)
	case "DynamoDB":
		name := tableName(requestInput)
		tags[ext.DynamoDBTableName] = name
		tags[ext.DynamoDBTableARN] = dynamoDBTableARN(name)
	case "Lambda":
		tags[ext.LambdaFunctionARN] = lambdaFunctionARN(functionName(requestInput))
	case "Kinesis":
		name, arn := streamIdentifiers(requestInput)
		tags[ext.KinesisStreamName] = coalesceNameOrArnResource(name, arn)
		tags[ext.KinesisStreamARN] = aws.ToString(arn)
	case "EventBridge":
		tags[ext.EventBridgeRuleName] = ruleName(requestInput)
	case "SFN":
		tags[ext.SFNStateMachineName] = stateMachineName(requestInput)
		tags[ext.SFNStateMachineARN] = stateMachineARN(requestInput)
	default:
		tagMapPool.Put(tags)
		return nil, false
	}

	return tags, true
}

func queueURL(requestInput middleware.InitializeInput) string {
	switch params := requestInput.Parameters.(type) {
	case *sqs.SendMessageInput:
		return aws.ToString(params.QueueUrl)
	case *sqs.DeleteMessageInput:
		return aws.ToString(params.QueueUrl)
	case *sqs.DeleteMessageBatchInput:
		return aws.ToString(params.QueueUrl)
	case *sqs.ReceiveMessageInput:
		return aws.ToString(params.QueueUrl)
	case *sqs.SendMessageBatchInput:
		return aws.ToString(params.QueueUrl)
	case *sqs.ChangeMessageVisibilityInput:
		return aws.ToString(params.QueueUrl)
	case *sqs.ChangeMessageVisibilityBatchInput:
		return aws.ToString(params.QueueUrl)
	case *sqs.GetQueueAttributesInput:
		return aws.ToString(params.QueueUrl)
	case *sqs.PurgeQueueInput:
		return aws.ToString(params.QueueUrl)
	case *sqs.SetQueueAttributesInput:
		return aws.ToString(params.QueueUrl)
	}
	return ""
}

func extractSQSMetadata(queueURL string, region string, partition string) (queueName string, arn string) {
	// Remove trailing slash if present
	if len(queueURL) > 0 && queueURL[len(queueURL)-1] == '/' {
		queueURL = queueURL[:len(queueURL)-1]
	}

	// *.amazonaws.com/{accountID}/{queueName}
	parts := strings.Split(queueURL, "/")
	if len(parts) < 2 {
		return "", ""
	}

	queueName = parts[len(parts)-1]
	accountID := parts[len(parts)-2]

	arn = strings.Join([]string{"arn", partition, "sqs", region, accountID, queueName}, ":")
	return queueName, arn
}

func bucketName(requestInput middleware.InitializeInput) string {
	switch params := requestInput.Parameters.(type) {
	case *s3.ListObjectsInput:
		return *params.Bucket
	case *s3.ListObjectsV2Input:
		return *params.Bucket
	case *s3.PutObjectInput:
		return *params.Bucket
	case *s3.GetObjectInput:
		return *params.Bucket
	case *s3.DeleteObjectInput:
		return *params.Bucket
	case *s3.DeleteObjectsInput:
		return *params.Bucket
	}
	return ""
}

func destinationTagValue(requestInput middleware.InitializeInput) (tag string, value string) {
	tag = ext.SNSTopicName
	var s string
	switch params := requestInput.Parameters.(type) {
	case *sns.PublishInput:
		switch {
		case params.TopicArn != nil:
			s = *params.TopicArn
		case params.TargetArn != nil:
			tag = ext.SNSTargetName
			s = *params.TargetArn
		default:
			return "destination", "empty"
		}
	case *sns.CreateTopicInput:
		return tag, aws.ToString(params.Name)
	default:
		s = topicARN(requestInput)
	}
	parts := strings.Split(s, ":")
	return tag, parts[len(parts)-1]
}

// topicARN returns the TopicArn of an SNS request, or the empty string if the
// request does not carry one. TargetArn is not a topic ARN and is not returned.
func topicARN(requestInput middleware.InitializeInput) string {
	switch params := requestInput.Parameters.(type) {
	case *sns.PublishInput:
		return aws.ToString(params.TopicArn)
	case *sns.PublishBatchInput:
		return aws.ToString(params.TopicArn)
	case *sns.GetTopicAttributesInput:
		return aws.ToString(params.TopicArn)
	case *sns.ListSubscriptionsByTopicInput:
		return aws.ToString(params.TopicArn)
	case *sns.RemovePermissionInput:
		return aws.ToString(params.TopicArn)
	case *sns.SetTopicAttributesInput:
		return aws.ToString(params.TopicArn)
	case *sns.SubscribeInput:
		return aws.ToString(params.TopicArn)
	}
	return ""
}

func tableName(requestInput middleware.InitializeInput) string {
	switch params := requestInput.Parameters.(type) {
	case *dynamodb.GetItemInput:
		return aws.ToString(params.TableName)
	case *dynamodb.PutItemInput:
		return aws.ToString(params.TableName)
	case *dynamodb.QueryInput:
		return aws.ToString(params.TableName)
	case *dynamodb.ScanInput:
		return aws.ToString(params.TableName)
	case *dynamodb.UpdateItemInput:
		return aws.ToString(params.TableName)
	case *dynamodb.DeleteItemInput:
		return aws.ToString(params.TableName)
	}
	return ""
}

// dynamoDBTableARN returns tableName if it is a DynamoDB table ARN,
// arn:<partition>:dynamodb:<region>:<account>:table/<name>, and "" otherwise.
func dynamoDBTableARN(tableName string) string {
	parts := strings.SplitN(tableName, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[1] == "" || parts[2] != "dynamodb" ||
		parts[3] == "" || parts[4] == "" {
		return ""
	}
	name, ok := strings.CutPrefix(parts[5], "table/")
	if !ok || name == "" || strings.Contains(name, "/") {
		return ""
	}
	return tableName
}

// lambdaFunctionARN returns functionName if it is a full function ARN, and ""
// otherwise. Like dd-trace-java, it is tagged as sent, including a version or
// alias qualifier, and a partial ARN (account:function:name) or a name is
// not, because its partition and region are unknown.
func lambdaFunctionARN(functionName string) string {
	if strings.HasPrefix(functionName, "arn:") {
		return functionName
	}
	return ""
}

// functionName returns the FunctionName of a Lambda request, which can be a
// name, a partial ARN or a full ARN, or "" if the request has none.
func functionName(requestInput middleware.InitializeInput) string {
	switch params := requestInput.Parameters.(type) {
	case *lambda.InvokeInput:
		return aws.ToString(params.FunctionName)
	case *lambda.InvokeAsyncInput:
		return aws.ToString(params.FunctionName)
	case *lambda.InvokeWithResponseStreamInput:
		return aws.ToString(params.FunctionName)
	case *lambda.GetFunctionInput:
		return aws.ToString(params.FunctionName)
	case *lambda.GetFunctionConfigurationInput:
		return aws.ToString(params.FunctionName)
	case *lambda.DeleteFunctionInput:
		return aws.ToString(params.FunctionName)
	case *lambda.UpdateFunctionCodeInput:
		return aws.ToString(params.FunctionName)
	case *lambda.UpdateFunctionConfigurationInput:
		return aws.ToString(params.FunctionName)
	case *lambda.PublishVersionInput:
		return aws.ToString(params.FunctionName)
	case *lambda.AddPermissionInput:
		return aws.ToString(params.FunctionName)
	case *lambda.RemovePermissionInput:
		return aws.ToString(params.FunctionName)
	case *lambda.GetPolicyInput:
		return aws.ToString(params.FunctionName)
	}
	return ""
}

func streamName(requestInput middleware.InitializeInput) string {
	return coalesceNameOrArnResource(streamIdentifiers(requestInput))
}

// streamIdentifiers returns the StreamName and StreamARN of a Kinesis request.
// Either may be nil: a request can identify a stream by name, by ARN or both.
func streamIdentifiers(requestInput middleware.InitializeInput) (name *string, arn *string) {
	switch params := requestInput.Parameters.(type) {
	case *kinesis.PutRecordInput:
		return params.StreamName, params.StreamARN
	case *kinesis.PutRecordsInput:
		return params.StreamName, params.StreamARN
	case *kinesis.AddTagsToStreamInput:
		return params.StreamName, params.StreamARN
	case *kinesis.RemoveTagsFromStreamInput:
		return params.StreamName, params.StreamARN
	case *kinesis.CreateStreamInput:
		// CreateStreamInput has no StreamARN: the stream does not exist yet.
		return params.StreamName, nil
	case *kinesis.DeleteStreamInput:
		return params.StreamName, params.StreamARN
	case *kinesis.DescribeStreamInput:
		return params.StreamName, params.StreamARN
	case *kinesis.DescribeStreamSummaryInput:
		return params.StreamName, params.StreamARN
	case *kinesis.GetShardIteratorInput:
		return params.StreamName, params.StreamARN
	case *kinesis.GetRecordsInput:
		return nil, params.StreamARN
	}
	return nil, nil
}

func ruleName(requestInput middleware.InitializeInput) string {
	switch params := requestInput.Parameters.(type) {
	case *eventbridge.PutRuleInput:
		return *params.Name
	case *eventbridge.DescribeRuleInput:
		return *params.Name
	case *eventbridge.DeleteRuleInput:
		return *params.Name
	case *eventbridge.DisableRuleInput:
		return *params.Name
	case *eventbridge.EnableRuleInput:
		return *params.Name
	case *eventbridge.PutTargetsInput:
		return *params.Rule
	case *eventbridge.RemoveTargetsInput:
		return *params.Rule
	}
	return ""
}

func stateMachineName(requestInput middleware.InitializeInput) string {
	var stateMachineArn string

	switch params := requestInput.Parameters.(type) {
	case *sfn.CreateStateMachineInput:
		return aws.ToString(params.Name)
	case *sfn.StopExecutionInput:
		if params.ExecutionArn != nil {
			return stateMachineNameFromExecutionARN(*params.ExecutionArn)
		}
	case *sfn.DescribeExecutionInput:
		if params.ExecutionArn != nil {
			return stateMachineNameFromExecutionARN(*params.ExecutionArn)
		}
	default:
		stateMachineArn = stateMachineARN(requestInput)
	}
	parts := strings.Split(stateMachineArn, ":")
	return parts[len(parts)-1]
}

// stateMachineNameFromExecutionARN returns the state machine name of an
// execution ARN, arn:<partition>:states:<region>:<account>:execution:<name>:<id>,
// which is the second to last part when split on colons. It does not check the
// other parts, so a:b:c returns b. It returns "" for fewer than three parts,
// such as a two part MyStateMachine:my-execution. The SDK only checks that the
// ARN is set, so the value can be anything.
func stateMachineNameFromExecutionARN(executionARN string) string {
	parts := strings.Split(executionARN, ":")
	if len(parts) < 3 {
		return ""
	}
	return parts[len(parts)-2]
}

// stateMachineARN returns the StateMachineArn of a Step Functions request, or
// the empty string if the request does not carry one.
func stateMachineARN(requestInput middleware.InitializeInput) string {
	switch params := requestInput.Parameters.(type) {
	case *sfn.DescribeStateMachineInput:
		return aws.ToString(params.StateMachineArn)
	case *sfn.StartExecutionInput:
		return aws.ToString(params.StateMachineArn)
	case *sfn.StartSyncExecutionInput:
		return aws.ToString(params.StateMachineArn)
	case *sfn.ListExecutionsInput:
		return aws.ToString(params.StateMachineArn)
	case *sfn.UpdateStateMachineInput:
		return aws.ToString(params.StateMachineArn)
	case *sfn.DeleteStateMachineInput:
		return aws.ToString(params.StateMachineArn)
	}
	return ""
}

func (mw *traceMiddleware) deserializeTraceMiddleware(stack *middleware.Stack) error {
	if existing, ok := stack.Deserialize.Get(deserializeTraceMiddlewareID); ok {
		if _, ours := existing.(*deserializeMiddleware); ours {
			return nil
		}
	}
	return stack.Deserialize.Add(&deserializeMiddleware{middleware.DeserializeMiddlewareFunc(deserializeTraceMiddlewareID, func(
		ctx context.Context, in middleware.DeserializeInput, next middleware.DeserializeHandler,
	) (
		out middleware.DeserializeOutput, metadata middleware.Metadata, err error,
	) {
		span, _ := tracer.SpanFromContext(ctx)

		// Get values out of the request.
		if req, ok := in.Request.(*smithyhttp.Request); ok {
			// Make a copy of the URL so we don't modify the outgoing request
			url := *req.URL
			url.User = nil // Do not include userinfo in the HTTPURL tag.
			// Obfuscate the query string (for example, a presigned URL signature),
			// or remove it when it must not be reported.
			redactURLQuery(&url)
			span.SetTag(ext.HTTPMethod, req.Method)
			span.SetTag(ext.HTTPURL, url.String())
			span.SetTag(ext.AWSAgent, req.Header.Get("User-Agent"))
		}

		// Continue through the middleware chain which eventually sends the request.
		out, metadata, err = next.HandleDeserialize(ctx, in)

		// Get values out of the response.
		if res, ok := out.RawResponse.(*smithyhttp.Response); ok {
			span.SetTag(ext.HTTPCode, res.StatusCode)
		}

		// Extract the request id.
		if requestID, ok := awsmiddleware.GetRequestIDMetadata(metadata); ok {
			span.SetTag(ext.AWSRequestID, requestID)
		}

		// Create span pointers
		spanpointers.AddSpanPointers(ctx, in, out, span)

		return out, metadata, err
	})}, middleware.Before)
}

func spanName(awsService, awsOperation string) string {
	return instr.OperationName(instrumentation.ComponentDefault, instrumentation.OperationContext{
		ext.AWSService:   awsService,
		ext.AWSOperation: awsOperation,
	})
}

func serviceNameWithSource(cfg *config, awsService string) tracer.StartSpanOption {
	if cfg.serviceName != "" {
		return instrumentation.ServiceNameWithSource(cfg.serviceName, cfg.serviceSource)
	}
	return instrumentation.ServiceNameWithSource(
		instr.ServiceName(instrumentation.ComponentDefault, instrumentation.OperationContext{
			ext.AWSService: awsService,
		}),
		string(instrumentation.PackageAWSSDKGoV2),
	)
}

func coalesceNameOrArnResource(name *string, arnVal *string) string {
	if name != nil {
		return *name
	}

	if arnVal != nil {
		parts := strings.Split(*arnVal, "/")
		return parts[len(parts)-1]
	}

	return ""
}

// redactURLQuery obfuscates the query string of u for the http.url tag (for
// example, a presigned URL signature), or removes it when it must not be
// reported. u must be a copy of the request URL. An opaque URL can also
// contain user information and a query string: the user information is
// removed, and the query string is moved to RawQuery before the obfuscation.
func redactURLQuery(u *url.URL) {
	if rest, ok := strings.CutPrefix(u.Opaque, "//"); ok {
		authority, path := rest, ""
		if i := strings.IndexAny(rest, "/?#"); i >= 0 {
			authority, path = rest[:i], rest[i:]
		}
		if i := strings.LastIndexByte(authority, '@'); i >= 0 {
			u.Opaque = "//" + authority[i+1:] + path
		}
	}
	if opaque, query, ok := strings.Cut(u.Opaque, "?"); ok {
		u.Opaque = opaque
		if u.RawQuery != "" {
			query += "&" + u.RawQuery
		}
		u.RawQuery = query
	}
	u.RawQuery = httptrace.ObfuscateQueryString(u.RawQuery, httptrace.ForClientSpan())
	u.ForceQuery = false
}
