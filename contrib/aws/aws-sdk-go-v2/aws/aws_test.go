// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package aws

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	eventBridgeTypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	"github.com/aws/aws-sdk-go-v2/service/kinesis"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/datastreams"
	"github.com/DataDog/dd-trace-go/v2/datastreams/options"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"
)

const pathwayContextKey = "dd-pathway-ctx-base64"

func TestAppendMiddleware(t *testing.T) {
	tests := []struct {
		name               string
		responseStatus     int
		responseBody       []byte
		expectedStatusCode int
	}{
		{
			name:               "test mocked sqs failure request",
			responseStatus:     400,
			expectedStatusCode: 400,
		},
		{
			name:               "test mocked sqs success request",
			responseStatus:     200,
			expectedStatusCode: 200,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			var wire wireRecorder
			server := mockAWSRecording(tt.expectedStatusCode, &wire)
			defer server.Close()

			resolver := aws.EndpointResolverFunc(func(_, _ string) (aws.Endpoint, error) {
				return aws.Endpoint{
					PartitionID:   "aws",
					URL:           server.URL,
					SigningRegion: "eu-west-1",
				}, nil
			})

			awsCfg := aws.Config{
				Region:           "eu-west-1",
				Credentials:      aws.AnonymousCredentials{},
				EndpointResolver: resolver,
			}

			AppendMiddleware(&awsCfg)

			sqsClient := sqs.NewFromConfig(awsCfg)
			// TODO(darccio): assert.NoError
			sqsClient.SendMessage(context.Background(), &sqs.SendMessageInput{
				MessageBody: aws.String("foobar"),
				QueueUrl:    aws.String("https://sqs.us-west-2.amazonaws.com/123456789012/MyQueueName"),
			})

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)

			s := spans[0]
			assert.Equal(t, "SQS.request", s.OperationName())
			assert.Contains(t, s.Tag("aws.agent"), "aws-sdk-go-v2")
			assert.Equal(t, "SendMessage", s.Tag("aws.operation"))
			assert.Equal(t, "SQS", s.Tag("aws.service"))
			assert.Equal(t, "SQS", s.Tag("aws_service"))
			assert.Equal(t, "MyQueueName", s.Tag("queuename"))
			assert.Equal(t, "https://sqs.us-west-2.amazonaws.com/123456789012/MyQueueName", s.Tag(ext.SQSQueueURL))
			assert.Equal(t, "arn:aws:sqs:eu-west-1:123456789012:MyQueueName", s.Tag("cloud.resource_id"))

			assert.Equal(t, "eu-west-1", s.Tag("aws.region"))
			assert.Equal(t, "eu-west-1", s.Tag("region"))
			assert.Equal(t, "aws", s.Tag(ext.AWSPartition))
			assert.Equal(t, "SQS.SendMessage", s.Tag(ext.ResourceName))
			assert.Equal(t, "aws.SQS", s.Tag(ext.ServiceName))
			assert.Equal(t, float64(tt.expectedStatusCode), s.Tag(ext.HTTPCode))
			if tt.expectedStatusCode == 200 {
				assert.Equal(t, "test_req", s.Tag("aws.request_id"))
			}
			assert.Equal(t, "POST", s.Tag(ext.HTTPMethod))
			assertHTTPURL(t, server, &wire, s)
			assert.Equal(t, "aws/aws-sdk-go-v2/aws", s.Tag(ext.Component))
			assert.Equal(t, ext.SpanKindClient, s.Tag(ext.SpanKind))
			assert.Equal(t, componentName, s.Integration())
		})
	}
}

func TestAppendMiddlewareSqsDeleteMessage(t *testing.T) {
	tests := []struct {
		name               string
		responseStatus     int
		responseBody       []byte
		expectedStatusCode int
	}{
		{
			name:               "test mocked sqs failure request",
			responseStatus:     400,
			expectedStatusCode: 400,
		},
		{
			name:               "test mocked sqs success request",
			responseStatus:     200,
			expectedStatusCode: 200,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			var wire wireRecorder
			server := mockAWSRecording(tt.expectedStatusCode, &wire)
			defer server.Close()

			resolver := aws.EndpointResolverFunc(func(_, _ string) (aws.Endpoint, error) {
				return aws.Endpoint{
					PartitionID:   "aws",
					URL:           server.URL,
					SigningRegion: "eu-west-1",
				}, nil
			})

			awsCfg := aws.Config{
				Region:           "eu-west-1",
				Credentials:      aws.AnonymousCredentials{},
				EndpointResolver: resolver,
			}

			AppendMiddleware(&awsCfg)

			sqsClient := sqs.NewFromConfig(awsCfg)
			sqsClient.DeleteMessage(context.Background(), &sqs.DeleteMessageInput{
				QueueUrl:      aws.String("https://sqs.us-west-2.amazonaws.com/123456789012/MyQueueName"),
				ReceiptHandle: aws.String("foobar"),
			})

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)

			s := spans[0]
			assert.Equal(t, "SQS.request", s.OperationName())
			assert.Contains(t, s.Tag("aws.agent"), "aws-sdk-go-v2")
			assert.Equal(t, "DeleteMessage", s.Tag("aws.operation"))
			assert.Equal(t, "SQS", s.Tag("aws.service"))
			assert.Equal(t, "SQS", s.Tag("aws_service"))
			assert.Equal(t, "MyQueueName", s.Tag("queuename"))
			assert.Equal(t, "https://sqs.us-west-2.amazonaws.com/123456789012/MyQueueName", s.Tag(ext.SQSQueueURL))
			assert.Equal(t, "arn:aws:sqs:eu-west-1:123456789012:MyQueueName", s.Tag("cloud.resource_id"))

			assert.Equal(t, "eu-west-1", s.Tag("aws.region"))
			assert.Equal(t, "eu-west-1", s.Tag("region"))
			assert.Equal(t, "aws", s.Tag(ext.AWSPartition))
			assert.Equal(t, "SQS.DeleteMessage", s.Tag(ext.ResourceName))
			assert.Equal(t, "aws.SQS", s.Tag(ext.ServiceName))
			assert.Equal(t, float64(tt.expectedStatusCode), s.Tag(ext.HTTPCode))
			if tt.expectedStatusCode == 200 {
				assert.Equal(t, "test_req", s.Tag("aws.request_id"))
			}
			assert.Equal(t, "POST", s.Tag(ext.HTTPMethod))
			assertHTTPURL(t, server, &wire, s)
			assert.Equal(t, "aws/aws-sdk-go-v2/aws", s.Tag(ext.Component))
			assert.Equal(t, ext.SpanKindClient, s.Tag(ext.SpanKind))
			assert.Equal(t, componentName, s.Integration())
		})
	}
}

func TestAppendMiddlewareSqsReceiveMessage(t *testing.T) {
	tests := []struct {
		name               string
		responseStatus     int
		responseBody       []byte
		expectedStatusCode int
	}{
		{
			name:               "test mocked sqs failure request",
			responseStatus:     400,
			expectedStatusCode: 400,
		},
		{
			name:               "test mocked sqs success request",
			responseStatus:     200,
			expectedStatusCode: 200,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			var wire wireRecorder
			server := mockAWSRecording(tt.expectedStatusCode, &wire)
			defer server.Close()

			resolver := aws.EndpointResolverFunc(func(_, _ string) (aws.Endpoint, error) {
				return aws.Endpoint{
					PartitionID:   "aws",
					URL:           server.URL,
					SigningRegion: "eu-west-1",
				}, nil
			})

			awsCfg := aws.Config{
				Region:           "eu-west-1",
				Credentials:      aws.AnonymousCredentials{},
				EndpointResolver: resolver,
			}

			AppendMiddleware(&awsCfg)

			sqsClient := sqs.NewFromConfig(awsCfg)
			sqsClient.ReceiveMessage(context.Background(), &sqs.ReceiveMessageInput{
				QueueUrl: aws.String("https://sqs.us-west-2.amazonaws.com/123456789012/MyQueueName"),
			})

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)

			s := spans[0]
			assert.Equal(t, "SQS.request", s.OperationName())
			assert.Contains(t, s.Tag("aws.agent"), "aws-sdk-go-v2")
			assert.Equal(t, "ReceiveMessage", s.Tag("aws.operation"))
			assert.Equal(t, "SQS", s.Tag("aws.service"))
			assert.Equal(t, "SQS", s.Tag("aws_service"))
			assert.Equal(t, "MyQueueName", s.Tag("queuename"))
			assert.Equal(t, "https://sqs.us-west-2.amazonaws.com/123456789012/MyQueueName", s.Tag(ext.SQSQueueURL))
			assert.Equal(t, "arn:aws:sqs:eu-west-1:123456789012:MyQueueName", s.Tag("cloud.resource_id"))

			assert.Equal(t, "eu-west-1", s.Tag("aws.region"))
			assert.Equal(t, "eu-west-1", s.Tag("region"))
			assert.Equal(t, "aws", s.Tag(ext.AWSPartition))
			assert.Equal(t, "SQS", s.Tag("aws.service"))
			assert.Equal(t, "SQS.ReceiveMessage", s.Tag(ext.ResourceName))
			assert.Equal(t, "aws.SQS", s.Tag(ext.ServiceName))
			assert.Equal(t, float64(tt.expectedStatusCode), s.Tag(ext.HTTPCode))
			if tt.expectedStatusCode == 200 {
				assert.Equal(t, "test_req", s.Tag("aws.request_id"))
			}
			assert.Equal(t, "POST", s.Tag(ext.HTTPMethod))
			assertHTTPURL(t, server, &wire, s)
			assert.Equal(t, "aws/aws-sdk-go-v2/aws", s.Tag(ext.Component))
			assert.Equal(t, ext.SpanKindClient, s.Tag(ext.SpanKind))
			assert.Equal(t, componentName, s.Integration())
		})
	}
}

func TestAppendMiddlewareSqsSendMessage(t *testing.T) {
	t.Setenv("DD_DATA_STREAMS_ENABLED", "true")
	mt := mocktracer.Start()
	defer mt.Stop()

	var sent sqs.SendMessageInput
	awsCfg := aws.Config{
		Region:      "eu-west-1",
		Credentials: aws.AnonymousCredentials{},
		HTTPClient:  captureSQSRequest(&sent),
	}

	AppendMiddleware(&awsCfg)

	sqsClient := sqs.NewFromConfig(awsCfg)
	sendMessageInput := &sqs.SendMessageInput{
		MessageBody: aws.String("test message"),
		QueueUrl:    aws.String("https://sqs.eu-west-1.amazonaws.com/123456789012/MyQueueName"),
	}
	upstreamCtx, _ := tracer.SetDataStreamsCheckpoint(context.Background(), "direction:in", "topic:upstream", "type:kafka")
	expectedCtx, ok := tracer.SetDataStreamsCheckpointWithParams(
		upstreamCtx,
		options.CheckpointParams{PayloadSize: sqsMessageSizeForTest(sendMessageInput)},
		"direction:out",
		"type:sqs",
		"topic:"+sqsQueueNameForTest(sendMessageInput.QueueUrl),
	)
	require.True(t, ok)
	expectedPathway, ok := datastreams.PathwayFromContext(expectedCtx)
	require.True(t, ok)

	_, err := sqsClient.SendMessage(upstreamCtx, sendMessageInput)
	require.NoError(t, err)

	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)

	s := spans[0]
	assert.Equal(t, "SQS.request", s.OperationName())
	assert.Equal(t, "SendMessage", s.Tag("aws.operation"))
	assert.Equal(t, "SQS", s.Tag("aws.service"))
	assert.Equal(t, "MyQueueName", s.Tag("queuename"))
	assert.Equal(t, "arn:aws:sqs:eu-west-1:123456789012:MyQueueName", s.Tag("cloud.resource_id"))
	assert.Equal(t, "https://sqs.eu-west-1.amazonaws.com/123456789012/MyQueueName", s.Tag(ext.SQSQueueURL))
	assert.Equal(t, "SQS.SendMessage", s.Tag(ext.ResourceName))
	assert.Equal(t, "aws.SQS", s.Tag(ext.ServiceName))

	// Check for trace context injection
	require.Nil(t, sendMessageInput.MessageAttributes)
	require.Contains(t, sent.MessageAttributes, "_datadog")
	ddAttr := sent.MessageAttributes["_datadog"]
	assert.Equal(t, "String", aws.ToString(ddAttr.DataType))
	require.NotEmpty(t, aws.ToString(ddAttr.StringValue))

	// Decode and verify the injected trace context
	var traceContext map[string]string
	err = json.Unmarshal([]byte(*ddAttr.StringValue), &traceContext)
	assert.NoError(t, err)
	assert.Contains(t, traceContext, "x-datadog-trace-id")
	assert.Contains(t, traceContext, "x-datadog-parent-id")
	assert.Contains(t, traceContext, pathwayContextKey)
	assert.NotEmpty(t, traceContext["x-datadog-trace-id"])
	assert.NotEmpty(t, traceContext["x-datadog-parent-id"])

	pathway, ok := datastreams.PathwayFromContext(datastreams.ExtractFromBase64Carrier(context.Background(), tracer.TextMapCarrier(traceContext)))
	require.True(t, ok)
	assert.Equal(t, expectedPathway.GetHash(), pathway.GetHash())
}

func TestAppendMiddlewareS3ListObjects(t *testing.T) {
	tests := []struct {
		name               string
		responseStatus     int
		responseBody       []byte
		expectedStatusCode int
	}{
		{
			name:               "test mocked s3 failure request",
			responseStatus:     400,
			expectedStatusCode: 400,
		},
		{
			name:               "test mocked s3 success request",
			responseStatus:     200,
			expectedStatusCode: 200,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			var wire wireRecorder
			server := mockAWSRecording(tt.expectedStatusCode, &wire)
			defer server.Close()

			resolver := aws.EndpointResolverFunc(func(_, _ string) (aws.Endpoint, error) {
				return aws.Endpoint{
					PartitionID:   "aws",
					URL:           server.URL,
					SigningRegion: "eu-west-1",
				}, nil
			})

			awsCfg := aws.Config{
				Region:           "eu-west-1",
				Credentials:      aws.AnonymousCredentials{},
				EndpointResolver: resolver,
			}

			AppendMiddleware(&awsCfg)

			s3Client := s3.NewFromConfig(awsCfg)
			s3Client.ListObjects(context.Background(), &s3.ListObjectsInput{
				Bucket: aws.String("MyBucketName"),
			})

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)

			s := spans[0]
			assert.Equal(t, "S3.request", s.OperationName())
			assert.Contains(t, s.Tag("aws.agent"), "aws-sdk-go-v2")
			assert.Equal(t, "ListObjects", s.Tag("aws.operation"))
			assert.Equal(t, "S3", s.Tag("aws.service"))
			assert.Equal(t, "S3", s.Tag("aws_service"))
			assert.Equal(t, "MyBucketName", s.Tag("bucketname"))

			assert.Equal(t, "eu-west-1", s.Tag("aws.region"))
			assert.Equal(t, "eu-west-1", s.Tag("region"))
			assert.Equal(t, "aws", s.Tag(ext.AWSPartition))
			assert.Equal(t, "S3.ListObjects", s.Tag(ext.ResourceName))
			assert.Equal(t, "aws.S3", s.Tag(ext.ServiceName))
			assert.Equal(t, float64(tt.expectedStatusCode), s.Tag(ext.HTTPCode))
			assert.Equal(t, "GET", s.Tag(ext.HTTPMethod))
			assertHTTPURL(t, server, &wire, s)
			assert.Contains(t, s.Tag(ext.HTTPURL), "/MyBucketName")
			assert.Equal(t, "aws/aws-sdk-go-v2/aws", s.Tag(ext.Component))
			assert.Equal(t, ext.SpanKindClient, s.Tag(ext.SpanKind))
			assert.Equal(t, componentName, s.Integration())
		})
	}
}

func TestAppendMiddlewareSnsPublish(t *testing.T) {
	tests := []struct {
		name               string
		publishInput       *sns.PublishInput
		tagKey             string
		expectedTagValue   string
		expectedTopicARN   any
		responseStatus     int
		responseBody       []byte
		expectedStatusCode int
	}{
		{
			name: "test mocked sns failure request",
			publishInput: &sns.PublishInput{
				Message:  aws.String("Hello world!"),
				TopicArn: aws.String("arn:aws:sns:us-east-1:111111111111:MyTopicName"),
			},
			tagKey:             "topicname",
			expectedTagValue:   "MyTopicName",
			expectedTopicARN:   "arn:aws:sns:us-east-1:111111111111:MyTopicName",
			responseStatus:     400,
			expectedStatusCode: 400,
		},
		{
			name: "test mocked sns destination topic arn success request",
			publishInput: &sns.PublishInput{
				Message:  aws.String("Hello world!"),
				TopicArn: aws.String("arn:aws:sns:us-east-1:111111111111:MyTopicName"),
			},
			tagKey:             "topicname",
			expectedTagValue:   "MyTopicName",
			expectedTopicARN:   "arn:aws:sns:us-east-1:111111111111:MyTopicName",
			responseStatus:     200,
			expectedStatusCode: 200,
		},
		{
			name: "test mocked sns destination target arn success request",
			publishInput: &sns.PublishInput{
				Message:   aws.String("Hello world!"),
				TargetArn: aws.String("arn:aws:sns:us-east-1:111111111111:MyTargetName"),
			},
			tagKey:             "targetname",
			expectedTagValue:   "MyTargetName",
			responseStatus:     200,
			expectedStatusCode: 200,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			var wire wireRecorder
			server := mockAWSRecording(tt.expectedStatusCode, &wire)
			defer server.Close()

			resolver := aws.EndpointResolverFunc(func(_, _ string) (aws.Endpoint, error) {
				return aws.Endpoint{
					PartitionID:   "aws",
					URL:           server.URL,
					SigningRegion: "eu-west-1",
				}, nil
			})

			awsCfg := aws.Config{
				Region:           "eu-west-1",
				Credentials:      aws.AnonymousCredentials{},
				EndpointResolver: resolver,
			}

			AppendMiddleware(&awsCfg)

			snsClient := sns.NewFromConfig(awsCfg)
			upstreamCtx, _ := tracer.SetDataStreamsCheckpoint(context.Background(), "direction:in", "topic:upstream", "type:kafka")
			expectedCtx, ok := tracer.SetDataStreamsCheckpointWithParams(
				upstreamCtx,
				options.CheckpointParams{PayloadSize: int64(snsPublishSizeForTest(tt.publishInput))},
				"direction:out",
				"type:sns",
				"topic:"+snsDestinationNameForTest(tt.publishInput.TopicArn, tt.publishInput.TargetArn),
			)
			require.True(t, ok)
			expectedPathway, ok := datastreams.PathwayFromContext(expectedCtx)
			require.True(t, ok)

			snsClient.Publish(upstreamCtx, tt.publishInput)

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)

			s := spans[0]
			assert.Equal(t, "SNS.request", s.OperationName())
			assert.Contains(t, s.Tag("aws.agent"), "aws-sdk-go-v2")
			assert.Equal(t, "Publish", s.Tag("aws.operation"))
			assert.Equal(t, "SNS", s.Tag("aws.service"))
			assert.Equal(t, "SNS", s.Tag("aws_service"))
			assert.Equal(t, tt.expectedTagValue, s.Tag(tt.tagKey))
			assert.Equal(t, tt.expectedTopicARN, s.Tag(ext.SNSTopicARN))

			assert.Equal(t, "eu-west-1", s.Tag("aws.region"))
			assert.Equal(t, "eu-west-1", s.Tag("region"))
			assert.Equal(t, "aws", s.Tag(ext.AWSPartition))
			assert.Equal(t, "SNS.Publish", s.Tag(ext.ResourceName))
			assert.Equal(t, "aws.SNS", s.Tag(ext.ServiceName))
			assert.Equal(t, float64(tt.expectedStatusCode), s.Tag(ext.HTTPCode))
			assert.Equal(t, "POST", s.Tag(ext.HTTPMethod))
			assertHTTPURL(t, server, &wire, s)
			assert.Equal(t, "aws/aws-sdk-go-v2/aws", s.Tag(ext.Component))
			assert.Equal(t, ext.SpanKindClient, s.Tag(ext.SpanKind))
			assert.Equal(t, componentName, s.Integration())

			// Check for trace context injection
			assert.NotNil(t, tt.publishInput.MessageAttributes)
			assert.Contains(t, tt.publishInput.MessageAttributes, "_datadog")
			ddAttr := tt.publishInput.MessageAttributes["_datadog"]
			assert.Equal(t, "Binary", *ddAttr.DataType)
			assert.NotEmpty(t, ddAttr.BinaryValue)

			// Decode and verify the injected trace context
			var traceContext map[string]string
			err := json.Unmarshal(ddAttr.BinaryValue, &traceContext)
			assert.NoError(t, err)
			assert.Contains(t, traceContext, "x-datadog-trace-id")
			assert.Contains(t, traceContext, "x-datadog-parent-id")
			assert.Contains(t, traceContext, pathwayContextKey)
			assert.NotEmpty(t, traceContext["x-datadog-trace-id"])
			assert.NotEmpty(t, traceContext["x-datadog-parent-id"])

			pathway, ok := datastreams.PathwayFromContext(datastreams.ExtractFromBase64Carrier(context.Background(), tracer.TextMapCarrier(traceContext)))
			require.True(t, ok)
			assert.Equal(t, expectedPathway.GetHash(), pathway.GetHash())
		})
	}
}

func TestAppendMiddlewareDynamodbGetItem(t *testing.T) {
	tests := []struct {
		name               string
		responseStatus     int
		responseBody       []byte
		expectedStatusCode int
	}{
		{
			name:               "test mocked dynamodb failure request",
			responseStatus:     400,
			expectedStatusCode: 400,
		},
		{
			name:               "test mocked dynamodb success request",
			responseStatus:     200,
			expectedStatusCode: 200,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			var wire wireRecorder
			server := mockAWSRecording(tt.expectedStatusCode, &wire)
			defer server.Close()

			resolver := aws.EndpointResolverFunc(func(_, _ string) (aws.Endpoint, error) {
				return aws.Endpoint{
					PartitionID:   "aws",
					URL:           server.URL,
					SigningRegion: "eu-west-1",
				}, nil
			})

			awsCfg := aws.Config{
				Region:           "eu-west-1",
				Credentials:      aws.AnonymousCredentials{},
				EndpointResolver: resolver,
			}

			AppendMiddleware(&awsCfg)

			dynamoClient := dynamodb.NewFromConfig(awsCfg)
			_, err := dynamoClient.Query(context.Background(), &dynamodb.QueryInput{
				TableName: aws.String("MyTableName"),
			})
			if tt.expectedStatusCode == 200 {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)

			s := spans[0]
			assert.Equal(t, "DynamoDB.request", s.OperationName())
			assert.Contains(t, s.Tag("aws.agent"), "aws-sdk-go-v2")
			assert.Equal(t, "Query", s.Tag("aws.operation"))
			assert.Equal(t, "DynamoDB", s.Tag("aws.service"))
			assert.Equal(t, "DynamoDB", s.Tag("aws_service"))
			assert.Equal(t, "MyTableName", s.Tag("tablename"))
			assert.Nil(t, s.Tag(ext.DynamoDBTableARN))

			assert.Equal(t, "eu-west-1", s.Tag("aws.region"))
			assert.Equal(t, "eu-west-1", s.Tag("region"))
			assert.Equal(t, "aws", s.Tag(ext.AWSPartition))
			assert.Equal(t, "DynamoDB.Query", s.Tag(ext.ResourceName))
			assert.Equal(t, "aws.DynamoDB", s.Tag(ext.ServiceName))
			assert.Equal(t, float64(tt.expectedStatusCode), s.Tag(ext.HTTPCode))
			assert.Equal(t, "POST", s.Tag(ext.HTTPMethod))
			assertHTTPURL(t, server, &wire, s)
			assert.Equal(t, "aws/aws-sdk-go-v2/aws", s.Tag(ext.Component))
			assert.Equal(t, ext.SpanKindClient, s.Tag(ext.SpanKind))
			assert.Equal(t, componentName, s.Integration())
		})
	}
}

func TestAppendMiddlewareKinesisPutRecord(t *testing.T) {
	tests := []struct {
		name               string
		streamARN          *string
		responseStatus     int
		responseBody       []byte
		expectedStatusCode int
	}{
		{
			name:               "test mocked kinesis failure request",
			responseStatus:     400,
			expectedStatusCode: 400,
		},
		{
			name:               "test mocked kinesis success request",
			responseStatus:     200,
			expectedStatusCode: 200,
		},
		{
			name:               "test mocked kinesis success request with stream ARN",
			streamARN:          aws.String("arn:aws:kinesis:eu-west-1:123456789012:stream/my-kinesis-stream"),
			responseStatus:     200,
			expectedStatusCode: 200,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			var wire wireRecorder
			server := mockAWSRecording(tt.expectedStatusCode, &wire)
			defer server.Close()

			resolver := aws.EndpointResolverFunc(func(_, _ string) (aws.Endpoint, error) {
				return aws.Endpoint{
					PartitionID:   "aws",
					URL:           server.URL,
					SigningRegion: "eu-west-1",
				}, nil
			})

			awsCfg := aws.Config{
				Region:           "eu-west-1",
				Credentials:      aws.AnonymousCredentials{},
				EndpointResolver: resolver,
			}

			AppendMiddleware(&awsCfg)

			kinesisClient := kinesis.NewFromConfig(awsCfg)
			putRecordInput := &kinesis.PutRecordInput{
				StreamName:   aws.String("my-kinesis-stream"),
				StreamARN:    tt.streamARN,
				Data:         []byte(`{"message":"Hello, Kinesis!"}`),
				PartitionKey: aws.String("my-partition-key"),
			}
			upstreamCtx, _ := tracer.SetDataStreamsCheckpoint(context.Background(), "direction:in", "topic:upstream", "type:kafka")
			expectedCtx, ok := tracer.SetDataStreamsCheckpointWithParams(
				upstreamCtx,
				options.CheckpointParams{PayloadSize: kinesisPutRecordSizeForTest(putRecordInput)},
				"direction:out",
				"type:kinesis",
				"topic:"+kinesisStreamNameForTest(putRecordInput.StreamName, putRecordInput.StreamARN),
			)
			require.True(t, ok)
			expectedPathway, ok := datastreams.PathwayFromContext(expectedCtx)
			require.True(t, ok)

			kinesisClient.PutRecord(upstreamCtx, putRecordInput)

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)

			s := spans[0]
			assert.Equal(t, "Kinesis.request", s.OperationName())
			assert.Contains(t, s.Tag("aws.agent"), "aws-sdk-go-v2")
			assert.Equal(t, "PutRecord", s.Tag("aws.operation"))
			assert.Equal(t, "Kinesis", s.Tag("aws.service"))
			assert.Equal(t, "Kinesis", s.Tag("aws_service"))
			assert.Equal(t, "my-kinesis-stream", s.Tag("streamname"))
			if tt.streamARN != nil {
				assert.Equal(t, *tt.streamARN, s.Tag(ext.KinesisStreamARN))
			} else {
				assert.Nil(t, s.Tag(ext.KinesisStreamARN))
			}

			assert.Equal(t, "eu-west-1", s.Tag("aws.region"))
			assert.Equal(t, "eu-west-1", s.Tag("region"))
			assert.Equal(t, "aws", s.Tag(ext.AWSPartition))
			assert.Equal(t, "Kinesis.PutRecord", s.Tag(ext.ResourceName))
			assert.Equal(t, "aws.Kinesis", s.Tag(ext.ServiceName))
			assert.Equal(t, float64(tt.expectedStatusCode), s.Tag(ext.HTTPCode))
			assert.Equal(t, "POST", s.Tag(ext.HTTPMethod))
			assertHTTPURL(t, server, &wire, s)
			assert.Equal(t, "aws/aws-sdk-go-v2/aws", s.Tag(ext.Component))
			assert.Equal(t, ext.SpanKindClient, s.Tag(ext.SpanKind))
			assert.Equal(t, componentName, s.Integration())

			var payload map[string]interface{}
			err := json.Unmarshal(putRecordInput.Data, &payload)
			require.NoError(t, err)
			ddData, ok := payload["_datadog"].(map[string]interface{})
			require.True(t, ok)
			assert.Contains(t, ddData, "x-datadog-trace-id")
			assert.Contains(t, ddData, "x-datadog-parent-id")
			assert.Contains(t, ddData, pathwayContextKey)

			carrier := tracer.TextMapCarrier{}
			for k, v := range ddData {
				if s, ok := v.(string); ok {
					carrier[k] = s
				}
			}

			pathway, ok := datastreams.PathwayFromContext(datastreams.ExtractFromBase64Carrier(context.Background(), carrier))
			require.True(t, ok)
			assert.Equal(t, expectedPathway.GetHash(), pathway.GetHash())
		})
	}
}

func TestAppendMiddlewareEventBridgePutRule(t *testing.T) {
	tests := []struct {
		name               string
		responseStatus     int
		responseBody       []byte
		expectedStatusCode int
	}{
		{
			name:               "test mocked eventbridge failure request",
			responseStatus:     400,
			expectedStatusCode: 400,
		},
		{
			name:               "test mocked eventbridge success request",
			responseStatus:     200,
			expectedStatusCode: 200,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			var wire wireRecorder
			server := mockAWSRecording(tt.expectedStatusCode, &wire)
			defer server.Close()

			resolver := aws.EndpointResolverFunc(func(_, _ string) (aws.Endpoint, error) {
				return aws.Endpoint{
					PartitionID:   "aws",
					URL:           server.URL,
					SigningRegion: "eu-west-1",
				}, nil
			})

			awsCfg := aws.Config{
				Region:           "eu-west-1",
				Credentials:      aws.AnonymousCredentials{},
				EndpointResolver: resolver,
			}

			AppendMiddleware(&awsCfg)

			eventbridgeClient := eventbridge.NewFromConfig(awsCfg)
			eventbridgeClient.PutRule(context.Background(), &eventbridge.PutRuleInput{
				Name: aws.String("my-event-rule-name"),
			})

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)

			s := spans[0]
			assert.Equal(t, "EventBridge.request", s.OperationName())
			assert.Contains(t, s.Tag("aws.agent"), "aws-sdk-go-v2")
			assert.Equal(t, "PutRule", s.Tag("aws.operation"))
			assert.Equal(t, "EventBridge", s.Tag("aws.service"))
			assert.Equal(t, "EventBridge", s.Tag("aws_service"))
			assert.Equal(t, "my-event-rule-name", s.Tag("rulename"))

			assert.Equal(t, "eu-west-1", s.Tag("aws.region"))
			assert.Equal(t, "eu-west-1", s.Tag("region"))
			assert.Equal(t, "aws", s.Tag(ext.AWSPartition))
			assert.Equal(t, "EventBridge.PutRule", s.Tag(ext.ResourceName))
			assert.Equal(t, "aws.EventBridge", s.Tag(ext.ServiceName))
			assert.Equal(t, float64(tt.expectedStatusCode), s.Tag(ext.HTTPCode))
			assert.Equal(t, "POST", s.Tag(ext.HTTPMethod))
			assertHTTPURL(t, server, &wire, s)
			assert.Equal(t, "aws/aws-sdk-go-v2/aws", s.Tag(ext.Component))
			assert.Equal(t, ext.SpanKindClient, s.Tag(ext.SpanKind))
			assert.Equal(t, componentName, s.Integration())
		})
	}
}

func TestAppendMiddlewareEventBridgePutEvents(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	expectedStatusCode := 200
	server := mockAWS(expectedStatusCode)
	defer server.Close()

	resolver := aws.EndpointResolverFunc(func(_, _ string) (aws.Endpoint, error) {
		return aws.Endpoint{
			PartitionID:   "aws",
			URL:           server.URL,
			SigningRegion: "eu-west-1",
		}, nil
	})

	awsCfg := aws.Config{
		Region:           "eu-west-1",
		Credentials:      aws.AnonymousCredentials{},
		EndpointResolver: resolver,
	}

	AppendMiddleware(&awsCfg)

	eventbridgeClient := eventbridge.NewFromConfig(awsCfg)
	putEventsInput := &eventbridge.PutEventsInput{
		Entries: []eventBridgeTypes.PutEventsRequestEntry{
			{
				EventBusName: aws.String("my-event-bus"),
				DetailType:   aws.String("order.created"),
				Detail:       aws.String(`{"key": "value"}`),
			},
		},
	}
	upstreamCtx, _ := tracer.SetDataStreamsCheckpoint(context.Background(), "direction:in", "topic:upstream", "type:kafka")
	expectedCtx, ok := tracer.SetDataStreamsCheckpointWithParams(
		upstreamCtx,
		options.CheckpointParams{PayloadSize: eventBridgePayloadSizeForTest(&putEventsInput.Entries[0])},
		eventBridgeEdgeTagsForTest(&putEventsInput.Entries[0])...,
	)
	require.True(t, ok)
	expectedPathway, ok := datastreams.PathwayFromContext(expectedCtx)
	require.True(t, ok)

	eventbridgeClient.PutEvents(upstreamCtx, putEventsInput)

	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)

	s := spans[0]
	assert.Equal(t, "PutEvents", s.Tag("aws.operation"))
	assert.Equal(t, "EventBridge.PutEvents", s.Tag(ext.ResourceName))

	// Check for trace context injection
	assert.Len(t, putEventsInput.Entries, 1)
	entry := putEventsInput.Entries[0]
	var detail map[string]interface{}
	err := json.Unmarshal([]byte(*entry.Detail), &detail)
	assert.NoError(t, err)
	assert.Contains(t, detail, "_datadog")
	ddData, ok := detail["_datadog"].(map[string]interface{})
	assert.True(t, ok)
	assert.Contains(t, ddData, "x-datadog-start-time")
	assert.Contains(t, ddData, "x-datadog-resource-name")
	assert.Contains(t, ddData, pathwayContextKey)
	assert.Equal(t, "my-event-bus", ddData["x-datadog-resource-name"])

	carrier := tracer.TextMapCarrier{}
	for k, v := range ddData {
		if s, ok := v.(string); ok {
			carrier[k] = s
		}
	}

	pathway, ok := datastreams.PathwayFromContext(datastreams.ExtractFromBase64Carrier(context.Background(), carrier))
	require.True(t, ok)
	assert.Equal(t, expectedPathway.GetHash(), pathway.GetHash())
}

func eventBridgeEdgeTagsForTest(entry *eventBridgeTypes.PutEventsRequestEntry) []string {
	return []string{
		"direction:out",
		"type:eventbridge",
		"topic:" + eventBridgeDetailTypeForTest(entry),
		"exchange:" + eventBridgeNameForTest(entry),
	}
}

func eventBridgeNameForTest(entry *eventBridgeTypes.PutEventsRequestEntry) string {
	if entry == nil || entry.EventBusName == nil || *entry.EventBusName == "" {
		return "default"
	}
	return *entry.EventBusName
}

func eventBridgeDetailTypeForTest(entry *eventBridgeTypes.PutEventsRequestEntry) string {
	if entry == nil || entry.DetailType == nil {
		return "unknown"
	}
	return *entry.DetailType
}

func eventBridgePayloadSizeForTest(entry *eventBridgeTypes.PutEventsRequestEntry) int64 {
	if entry == nil {
		return 0
	}

	var size int64
	if entry.Detail != nil {
		size += int64(len(*entry.Detail))
	}
	if entry.DetailType != nil {
		size += int64(len(*entry.DetailType))
	}
	if entry.EventBusName != nil {
		size += int64(len(*entry.EventBusName))
	}
	for _, resource := range entry.Resources {
		size += int64(len(resource))
	}
	if entry.Source != nil {
		size += int64(len(*entry.Source))
	}
	if entry.TraceHeader != nil {
		size += int64(len(*entry.TraceHeader))
	}
	return size
}

func sqsQueueNameForTest(queueURL *string) string {
	if queueURL == nil || *queueURL == "" {
		return ""
	}
	parts := strings.Split(strings.TrimRight(*queueURL, "/"), "/")
	return parts[len(parts)-1]
}

func sqsMessageSizeForTest(input *sqs.SendMessageInput) int64 {
	if input == nil {
		return 0
	}

	var size int64
	if input.MessageBody != nil {
		size += int64(len(*input.MessageBody))
	}
	for name, attr := range input.MessageAttributes {
		size += int64(len(name))
		if attr.DataType != nil {
			size += int64(len(*attr.DataType))
		}
		if attr.StringValue != nil {
			size += int64(len(*attr.StringValue))
		}
		size += int64(len(attr.BinaryValue))
	}
	return size
}

func snsDestinationNameForTest(topicArn *string, targetArn *string) string {
	switch {
	case topicArn != nil && *topicArn != "":
		return snsARNResourceNameForTest(*topicArn)
	case targetArn != nil && *targetArn != "":
		return snsARNResourceNameForTest(*targetArn)
	default:
		return ""
	}
}

func snsARNResourceNameForTest(arn string) string {
	parts := strings.Split(arn, ":")
	return parts[len(parts)-1]
}

func snsPublishSizeForTest(input *sns.PublishInput) int {
	if input == nil {
		return 0
	}

	size := 0
	if input.Message != nil {
		size += len(*input.Message)
	}
	for name, attr := range input.MessageAttributes {
		size += len(name)
		if attr.DataType != nil {
			size += len(*attr.DataType)
		}
		if attr.StringValue != nil {
			size += len(*attr.StringValue)
		}
		size += len(attr.BinaryValue)
	}
	return size
}

func kinesisStreamNameForTest(name *string, arn *string) string {
	if name != nil {
		return *name
	}
	if arn != nil {
		parts := strings.Split(*arn, "/")
		return parts[len(parts)-1]
	}
	return ""
}

func kinesisPutRecordSizeForTest(input *kinesis.PutRecordInput) int64 {
	if input == nil {
		return 0
	}
	var size int64 = int64(len(input.Data))
	if input.PartitionKey != nil {
		size += int64(len(*input.PartitionKey))
	}
	return size
}

func TestAppendMiddlewareSfnDescribeStateMachine(t *testing.T) {
	tests := []struct {
		name               string
		responseStatus     int
		responseBody       []byte
		expectedStatusCode int
	}{
		{
			name:               "test mocked sfn failure request",
			responseStatus:     400,
			expectedStatusCode: 400,
		},
		{
			name:               "test mocked sfn success request",
			responseStatus:     200,
			expectedStatusCode: 200,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			var wire wireRecorder
			server := mockAWSRecording(tt.expectedStatusCode, &wire)
			defer server.Close()

			resolver := aws.EndpointResolverFunc(func(_, _ string) (aws.Endpoint, error) {
				return aws.Endpoint{
					PartitionID:   "aws",
					URL:           server.URL,
					SigningRegion: "eu-west-1",
				}, nil
			})

			awsCfg := aws.Config{
				Region:           "eu-west-1",
				Credentials:      aws.AnonymousCredentials{},
				EndpointResolver: resolver,
			}

			AppendMiddleware(&awsCfg)

			sfnClient := sfn.NewFromConfig(awsCfg)
			sfnClient.DescribeStateMachine(context.Background(), &sfn.DescribeStateMachineInput{
				StateMachineArn: aws.String("arn:aws:states:us-west-2:123456789012:stateMachine:HelloWorld-StateMachine"),
			})

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)

			s := spans[0]
			assert.Equal(t, "SFN.request", s.OperationName())
			assert.Contains(t, s.Tag("aws.agent"), "aws-sdk-go-v2")
			assert.Equal(t, "DescribeStateMachine", s.Tag("aws.operation"))
			assert.Equal(t, "SFN", s.Tag("aws.service"))
			assert.Equal(t, "SFN", s.Tag("aws_service"))
			assert.Equal(t, "HelloWorld-StateMachine", s.Tag("statemachinename"))
			assert.Equal(t, "arn:aws:states:us-west-2:123456789012:stateMachine:HelloWorld-StateMachine", s.Tag(ext.SFNStateMachineARN))

			assert.Equal(t, "eu-west-1", s.Tag("aws.region"))
			assert.Equal(t, "eu-west-1", s.Tag("region"))
			assert.Equal(t, "aws", s.Tag(ext.AWSPartition))
			assert.Equal(t, "SFN.DescribeStateMachine", s.Tag(ext.ResourceName))
			assert.Equal(t, "aws.SFN", s.Tag(ext.ServiceName))
			assert.Equal(t, float64(tt.expectedStatusCode), s.Tag(ext.HTTPCode))
			assert.Equal(t, "POST", s.Tag(ext.HTTPMethod))
			assertHTTPURL(t, server, &wire, s)
			assert.Equal(t, "aws/aws-sdk-go-v2/aws", s.Tag(ext.Component))
			assert.Equal(t, ext.SpanKindClient, s.Tag(ext.SpanKind))
			assert.Equal(t, componentName, s.Integration())
		})
	}
}

func TestAppendMiddleware_ChainTerminated(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	awsCfg := aws.Config{}

	AppendMiddleware(&awsCfg)

	s3Client := s3.NewFromConfig(awsCfg)
	stackFn := func(stack *middleware.Stack) error {
		return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("stop", func(
			ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler,
		) (
			out middleware.InitializeOutput, metadata middleware.Metadata, err error,
		) {
			// Terminate the middleware chain by not calling the next handler
			out.Result = &s3.ListObjectsOutput{}
			return
		}), middleware.After)
	}
	s3Client.ListObjects(context.Background(), &s3.ListObjectsInput{
		Bucket: aws.String("MyBucketName"),
	}, s3.WithAPIOptions(stackFn))

	spans := mt.FinishedSpans()
	assert.Len(t, spans, 1)
}

func TestAppendMiddleware_InnerSpan(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	server := mockAWS(200)
	defer server.Close()

	resolver := aws.EndpointResolverFunc(func(_, _ string) (aws.Endpoint, error) {
		return aws.Endpoint{
			PartitionID:   "aws",
			URL:           server.URL,
			SigningRegion: "eu-west-1",
		}, nil
	})

	awsCfg := aws.Config{
		Region:           "eu-west-1",
		Credentials:      aws.AnonymousCredentials{},
		EndpointResolver: resolver,
	}

	AppendMiddleware(&awsCfg)

	s3Client := s3.NewFromConfig(awsCfg)
	stackFn := func(stack *middleware.Stack) error {
		return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("stop", func(
			ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler,
		) (
			out middleware.InitializeOutput, metadata middleware.Metadata, err error,
		) {
			// Start a new child span
			span, ctx := tracer.StartSpanFromContext(ctx, "inner span")
			defer span.Finish()
			out, metadata, err = next.HandleInitialize(ctx, in)
			return
		}), middleware.After)
	}
	s3Client.ListObjects(context.Background(), &s3.ListObjectsInput{
		Bucket: aws.String("MyBucketName"),
	}, s3.WithAPIOptions(stackFn))

	spans := mt.FinishedSpans()
	assert.Len(t, spans, 2)
}

func TestAppendMiddleware_WithNoTracer(t *testing.T) {
	server := mockAWS(200)
	defer server.Close()

	resolver := aws.EndpointResolverFunc(func(_, _ string) (aws.Endpoint, error) {
		return aws.Endpoint{
			PartitionID:   "aws",
			URL:           server.URL,
			SigningRegion: "eu-west-1",
		}, nil
	})

	awsCfg := aws.Config{
		Region:           "eu-west-1",
		Credentials:      aws.AnonymousCredentials{},
		EndpointResolver: resolver,
	}

	AppendMiddleware(&awsCfg)

	sqsClient := sqs.NewFromConfig(awsCfg)
	_, err := sqsClient.ListQueues(context.Background(), &sqs.ListQueuesInput{})
	assert.NoError(t, err)

}

// wireRecorder captures the request path a mock AWS server actually received.
type wireRecorder struct {
	mu   sync.Mutex
	seen string
}

func (w *wireRecorder) record(r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seen = r.URL.Path
}

func (w *wireRecorder) path() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.seen
}

// assertHTTPURL asserts that the http.url span tag equals the URL a mock AWS
// server actually received. The AWS SDK's exact path serialization is an
// internal detail that shifts across releases -- smithy-go v1.28.2 made
// JoinPath preserve a trailing slash, which turned the S3 ListObjects path
// from "/Bucket" into "/Bucket/" -- so this compares against the real wire
// request instead of a hardcoded path.
func assertHTTPURL(t *testing.T, server *httptest.Server, wire *wireRecorder, span *mocktracer.Span) {
	t.Helper()
	got, ok := span.Tag(ext.HTTPURL).(string)
	require.True(t, ok, "http.url tag missing or not a string")
	assert.Equal(t, server.URL+wire.path(), got)
}

// mockAWSRecording is mockAWS plus recording of the request path it received.
func mockAWSRecording(statusCode int, rec *wireRecorder) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			rec.record(r)
			w.Header().Set("X-Amz-RequestId", "test_req")
			w.WriteHeader(statusCode)
			w.Write([]byte(`{}`))
		}))
}

func mockAWS(statusCode int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Amz-RequestId", "test_req")
			w.WriteHeader(statusCode)
			w.Write([]byte(`{}`))
		}))
}

func TestAppendMiddleware_WithOpts(t *testing.T) {
	tests := []struct {
		name                string
		opts                []Option
		expectedServiceName string
		expectedRate        interface{}
	}{
		{
			name:                "with defaults",
			opts:                nil,
			expectedServiceName: "aws.SQS",
			expectedRate:        nil,
		},
		{
			name:                "with enabled",
			opts:                []Option{WithAnalytics(true)},
			expectedServiceName: "aws.SQS",
			expectedRate:        1.0,
		},
		{
			name:                "with disabled",
			opts:                []Option{WithAnalytics(false)},
			expectedServiceName: "aws.SQS",
			expectedRate:        nil,
		},
		{
			name:                "with service name",
			opts:                []Option{WithService("TestName")},
			expectedServiceName: "TestName",
			expectedRate:        nil,
		},
		{
			name:                "with override",
			opts:                []Option{WithAnalyticsRate(0.23)},
			expectedServiceName: "aws.SQS",
			expectedRate:        0.23,
		},
		{
			name:                "with rate outside boundary",
			opts:                []Option{WithAnalyticsRate(1.5)},
			expectedServiceName: "aws.SQS",
			expectedRate:        nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			server := mockAWS(200)
			defer server.Close()

			resolver := aws.EndpointResolverFunc(func(_, _ string) (aws.Endpoint, error) {
				return aws.Endpoint{
					PartitionID:   "aws",
					URL:           server.URL,
					SigningRegion: "eu-west-1",
				}, nil
			})

			awsCfg := aws.Config{
				Region:           "eu-west-1",
				Credentials:      aws.AnonymousCredentials{},
				EndpointResolver: resolver,
			}

			AppendMiddleware(&awsCfg, tt.opts...)

			sqsClient := sqs.NewFromConfig(awsCfg)
			sqsClient.ListQueues(context.Background(), &sqs.ListQueuesInput{})

			spans := mt.FinishedSpans()
			assert.Len(t, spans, 1)
			s := spans[0]
			assert.Equal(t, tt.expectedServiceName, s.Tag(ext.ServiceName))
			assert.Equal(t, tt.expectedRate, s.Tag(ext.EventSampleRate))
		})
	}
}

func TestHTTPCredentials(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	var auth string

	var wire wireRecorder
	server := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			wire.record(r)
			if enc, ok := r.Header["Authorization"]; ok {
				encoded := strings.TrimPrefix(enc[0], "Basic ")
				if b64, err := base64.StdEncoding.DecodeString(encoded); err == nil {
					auth = string(b64)
				}
			}

			w.Header().Set("X-Amz-RequestId", "test_req")
			w.WriteHeader(200)
			w.Write([]byte(`{}`))
		}))
	defer server.Close()

	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	u.User = url.UserPassword("myuser", "mypassword")

	resolver := aws.EndpointResolverFunc(func(_, _ string) (aws.Endpoint, error) {
		return aws.Endpoint{
			PartitionID:   "aws",
			URL:           u.String(),
			SigningRegion: "eu-west-1",
		}, nil
	})

	awsCfg := aws.Config{
		Region:           "eu-west-1",
		Credentials:      aws.AnonymousCredentials{},
		EndpointResolver: resolver,
	}

	AppendMiddleware(&awsCfg)

	sqsClient := sqs.NewFromConfig(awsCfg)
	sqsClient.ListQueues(context.Background(), &sqs.ListQueuesInput{})

	spans := mt.FinishedSpans()

	s := spans[0]
	assertHTTPURL(t, server, &wire, s)
	assert.NotContains(t, s.Tag(ext.HTTPURL), "mypassword")
	assert.NotContains(t, s.Tag(ext.HTTPURL), "myuser")
	// Make sure we haven't modified the outgoing request, and the server still
	// receives the auth request.
	assert.Equal(t, auth, "myuser:mypassword")
}

func TestWithErrorCheck(t *testing.T) {
	tests := []struct {
		name     string
		opts     []Option
		errExist bool
	}{
		{
			name:     "with defaults",
			opts:     nil,
			errExist: true,
		},
		{
			name: "with errCheck true",
			opts: []Option{WithErrorCheck(func(_ error) bool {
				return true
			})},
			errExist: true,
		}, {
			name: "with errCheck false",
			opts: []Option{WithErrorCheck(func(_ error) bool {
				return false
			})},
			errExist: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			server := mockAWS(400)
			defer server.Close()

			resolver := aws.EndpointResolverFunc(func(_, _ string) (aws.Endpoint, error) {
				return aws.Endpoint{
					PartitionID:   "aws",
					URL:           server.URL,
					SigningRegion: "eu-west-1",
				}, nil
			})

			awsCfg := aws.Config{
				Region:           "eu-west-1",
				Credentials:      aws.AnonymousCredentials{},
				EndpointResolver: resolver,
			}

			AppendMiddleware(&awsCfg, tt.opts...)

			sqsClient := sqs.NewFromConfig(awsCfg)
			sqsClient.ListQueues(context.Background(), &sqs.ListQueuesInput{})

			spans := mt.FinishedSpans()
			assert.Len(t, spans, 1)
			s := spans[0]
			assert.Equal(t, tt.errExist, s.Tag(ext.ErrorMsg) != nil)
		})
	}
}

func TestStreamName(t *testing.T) {
	dummyName := `my-stream`
	dummyArn := `arn:aws:kinesis:us-east-1:111111111111:stream/` + dummyName

	tests := []struct {
		name     string
		input    any
		expected string
	}{
		{
			name:     "PutRecords with ARN",
			input:    &kinesis.PutRecordsInput{StreamARN: &dummyArn},
			expected: dummyName,
		},
		{
			name:     "PutRecords with Name",
			input:    &kinesis.PutRecordsInput{StreamName: &dummyName},
			expected: dummyName,
		},
		{
			name:     "PutRecords with both",
			input:    &kinesis.PutRecordsInput{StreamName: &dummyName, StreamARN: &dummyArn},
			expected: dummyName,
		},
		{
			name:     "PutRecord with Name",
			input:    &kinesis.PutRecordInput{StreamName: &dummyName},
			expected: dummyName,
		},
		{
			name:     "CreateStream",
			input:    &kinesis.CreateStreamInput{StreamName: &dummyName},
			expected: dummyName,
		},
		{
			name:     "CreateStream with nothing",
			input:    &kinesis.CreateStreamInput{},
			expected: "",
		},
		{
			name:     "GetRecords",
			input:    &kinesis.GetRecordsInput{StreamARN: &dummyArn},
			expected: dummyName,
		},
		{
			name:     "GetRecords with nothing",
			input:    &kinesis.GetRecordsInput{},
			expected: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := middleware.InitializeInput{
				Parameters: tt.input,
			}
			val := streamName(req)
			assert.Equal(t, tt.expected, val)
		})
	}
}

func TestResourceTagsFromParams(t *testing.T) {
	const (
		queueURL        = "https://sqs.eu-west-1.amazonaws.com/123456789012/MyQueueName"
		topicARN        = "arn:aws:sns:eu-west-1:123456789012:MyTopicName"
		streamARN       = "arn:aws:kinesis:eu-west-1:123456789012:stream/my-stream"
		stateMachineARN = "arn:aws:states:eu-west-1:123456789012:stateMachine:MyStateMachine"
		executionARN    = "arn:aws:states:eu-west-1:123456789012:execution:MyStateMachine:my-execution"
		tableARN        = "arn:aws:dynamodb:eu-west-1:123456789012:table/MyTableName"
		functionARN     = "arn:aws:lambda:eu-west-1:123456789012:function:my-function"
	)
	tests := []struct {
		name     string
		service  string
		input    any
		expected map[string]string
	}{
		{
			name:    "SQS SendMessage",
			service: "SQS",
			input:   &sqs.SendMessageInput{QueueUrl: aws.String(queueURL)},
			expected: map[string]string{
				ext.SQSQueueName:    "MyQueueName",
				ext.CloudResourceID: "arn:aws:sqs:eu-west-1:123456789012:MyQueueName",
				ext.SQSQueueURL:     queueURL,
			},
		},
		{
			name:    "SQS ChangeMessageVisibility",
			service: "SQS",
			input:   &sqs.ChangeMessageVisibilityInput{QueueUrl: aws.String(queueURL)},
			expected: map[string]string{
				ext.SQSQueueName:    "MyQueueName",
				ext.CloudResourceID: "arn:aws:sqs:eu-west-1:123456789012:MyQueueName",
				ext.SQSQueueURL:     queueURL,
			},
		},
		{
			name:    "SQS ChangeMessageVisibilityBatch",
			service: "SQS",
			input:   &sqs.ChangeMessageVisibilityBatchInput{QueueUrl: aws.String(queueURL)},
			expected: map[string]string{
				ext.SQSQueueName:    "MyQueueName",
				ext.CloudResourceID: "arn:aws:sqs:eu-west-1:123456789012:MyQueueName",
				ext.SQSQueueURL:     queueURL,
			},
		},
		{
			name:    "SQS GetQueueAttributes",
			service: "SQS",
			input:   &sqs.GetQueueAttributesInput{QueueUrl: aws.String(queueURL)},
			expected: map[string]string{
				ext.SQSQueueName:    "MyQueueName",
				ext.CloudResourceID: "arn:aws:sqs:eu-west-1:123456789012:MyQueueName",
				ext.SQSQueueURL:     queueURL,
			},
		},
		{
			name:    "SQS PurgeQueue",
			service: "SQS",
			input:   &sqs.PurgeQueueInput{QueueUrl: aws.String(queueURL)},
			expected: map[string]string{
				ext.SQSQueueName:    "MyQueueName",
				ext.CloudResourceID: "arn:aws:sqs:eu-west-1:123456789012:MyQueueName",
				ext.SQSQueueURL:     queueURL,
			},
		},
		{
			name:    "SQS SetQueueAttributes",
			service: "SQS",
			input:   &sqs.SetQueueAttributesInput{QueueUrl: aws.String(queueURL)},
			expected: map[string]string{
				ext.SQSQueueName:    "MyQueueName",
				ext.CloudResourceID: "arn:aws:sqs:eu-west-1:123456789012:MyQueueName",
				ext.SQSQueueURL:     queueURL,
			},
		},
		{
			name:     "SQS SendMessage without queue URL",
			service:  "SQS",
			input:    &sqs.SendMessageInput{},
			expected: map[string]string{},
		},
		{
			name:    "SNS Publish with TopicArn",
			service: "SNS",
			input:   &sns.PublishInput{TopicArn: aws.String(topicARN)},
			expected: map[string]string{
				ext.SNSTopicName: "MyTopicName",
				ext.SNSTopicARN:  topicARN,
			},
		},
		{
			name:    "SNS Publish with TargetArn",
			service: "SNS",
			input:   &sns.PublishInput{TargetArn: aws.String("arn:aws:sns:eu-west-1:123456789012:MyTargetName")},
			expected: map[string]string{
				ext.SNSTargetName: "MyTargetName",
			},
		},
		{
			name:    "SNS PublishBatch",
			service: "SNS",
			input:   &sns.PublishBatchInput{TopicArn: aws.String(topicARN)},
			expected: map[string]string{
				ext.SNSTopicName: "MyTopicName",
				ext.SNSTopicARN:  topicARN,
			},
		},
		{
			name:    "SNS Subscribe",
			service: "SNS",
			input:   &sns.SubscribeInput{TopicArn: aws.String(topicARN)},
			expected: map[string]string{
				ext.SNSTopicName: "MyTopicName",
				ext.SNSTopicARN:  topicARN,
			},
		},
		{
			name:     "SNS GetTopicAttributes without TopicArn",
			service:  "SNS",
			input:    &sns.GetTopicAttributesInput{},
			expected: map[string]string{},
		},
		{
			name:    "SNS CreateTopic",
			service: "SNS",
			input:   &sns.CreateTopicInput{Name: aws.String("MyTopicName")},
			expected: map[string]string{
				ext.SNSTopicName: "MyTopicName",
			},
		},
		{
			name:     "SNS CreateTopic without name",
			service:  "SNS",
			input:    &sns.CreateTopicInput{},
			expected: map[string]string{},
		},
		{
			name:    "Kinesis PutRecord with ARN",
			service: "Kinesis",
			input:   &kinesis.PutRecordInput{StreamARN: aws.String(streamARN)},
			expected: map[string]string{
				ext.KinesisStreamName: "my-stream",
				ext.KinesisStreamARN:  streamARN,
			},
		},
		{
			name:    "Kinesis GetRecords with ARN",
			service: "Kinesis",
			input:   &kinesis.GetRecordsInput{StreamARN: aws.String(streamARN)},
			expected: map[string]string{
				ext.KinesisStreamName: "my-stream",
				ext.KinesisStreamARN:  streamARN,
			},
		},
		{
			name:    "Kinesis GetShardIterator with ARN",
			service: "Kinesis",
			input:   &kinesis.GetShardIteratorInput{StreamARN: aws.String(streamARN)},
			expected: map[string]string{
				ext.KinesisStreamName: "my-stream",
				ext.KinesisStreamARN:  streamARN,
			},
		},
		{
			name:    "Kinesis PutRecord with name",
			service: "Kinesis",
			input:   &kinesis.PutRecordInput{StreamName: aws.String("my-stream")},
			expected: map[string]string{
				ext.KinesisStreamName: "my-stream",
			},
		},
		{
			name:    "DynamoDB GetItem with name",
			service: "DynamoDB",
			input:   &dynamodb.GetItemInput{TableName: aws.String("MyTableName")},
			expected: map[string]string{
				ext.DynamoDBTableName: "MyTableName",
			},
		},
		{
			name:    "DynamoDB GetItem with ARN",
			service: "DynamoDB",
			input:   &dynamodb.GetItemInput{TableName: aws.String(tableARN)},
			expected: map[string]string{
				ext.DynamoDBTableName: tableARN,
				ext.DynamoDBTableARN:  tableARN,
			},
		},
		{
			name:    "DynamoDB Query with ARN",
			service: "DynamoDB",
			input:   &dynamodb.QueryInput{TableName: aws.String(tableARN)},
			expected: map[string]string{
				ext.DynamoDBTableName: tableARN,
				ext.DynamoDBTableARN:  tableARN,
			},
		},
		{
			name:     "DynamoDB GetItem without table",
			service:  "DynamoDB",
			input:    &dynamodb.GetItemInput{},
			expected: map[string]string{},
		},
		{
			name:    "Lambda Invoke with ARN",
			service: "Lambda",
			input:   &lambda.InvokeInput{FunctionName: aws.String(functionARN)},
			expected: map[string]string{
				ext.LambdaFunctionARN: functionARN,
			},
		},
		{
			name:    "Lambda InvokeWithResponseStream with qualified ARN",
			service: "Lambda",
			input:   &lambda.InvokeWithResponseStreamInput{FunctionName: aws.String(functionARN + ":prod")},
			expected: map[string]string{
				ext.LambdaFunctionARN: functionARN + ":prod",
			},
		},
		{
			name:     "Lambda Invoke with name",
			service:  "Lambda",
			input:    &lambda.InvokeInput{FunctionName: aws.String("my-function")},
			expected: map[string]string{},
		},
		{
			name:     "Lambda Invoke with partial ARN",
			service:  "Lambda",
			input:    &lambda.InvokeInput{FunctionName: aws.String("123456789012:function:my-function")},
			expected: map[string]string{},
		},
		{
			name:     "Lambda Invoke without function",
			service:  "Lambda",
			input:    &lambda.InvokeInput{},
			expected: map[string]string{},
		},
		{
			name:    "SFN StartExecution",
			service: "SFN",
			input:   &sfn.StartExecutionInput{StateMachineArn: aws.String(stateMachineARN)},
			expected: map[string]string{
				ext.SFNStateMachineName: "MyStateMachine",
				ext.SFNStateMachineARN:  stateMachineARN,
			},
		},
		{
			name:    "SFN StartSyncExecution",
			service: "SFN",
			input:   &sfn.StartSyncExecutionInput{StateMachineArn: aws.String(stateMachineARN)},
			expected: map[string]string{
				ext.SFNStateMachineName: "MyStateMachine",
				ext.SFNStateMachineARN:  stateMachineARN,
			},
		},
		{
			name:     "SFN StartExecution without ARN",
			service:  "SFN",
			input:    &sfn.StartExecutionInput{},
			expected: map[string]string{},
		},
		{
			name:    "SFN DescribeExecution does not derive the state machine ARN",
			service: "SFN",
			input:   &sfn.DescribeExecutionInput{ExecutionArn: aws.String(executionARN)},
			expected: map[string]string{
				ext.SFNStateMachineName: "MyStateMachine",
			},
		},
		{
			name:    "SFN CreateStateMachine",
			service: "SFN",
			input:   &sfn.CreateStateMachineInput{Name: aws.String("MyStateMachine")},
			expected: map[string]string{
				ext.SFNStateMachineName: "MyStateMachine",
			},
		},
		{
			name:     "SFN CreateStateMachine without name",
			service:  "SFN",
			input:    &sfn.CreateStateMachineInput{},
			expected: map[string]string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tags, ok := resourceTagsFromParams(middleware.InitializeInput{Parameters: tt.input}, tt.service, "eu-west-1", "aws")
			require.True(t, ok)
			// The middleware does not set tags with empty values.
			got := make(map[string]string, len(tags))
			for k, v := range tags {
				if v != "" {
					got[k] = v
				}
			}
			assert.Equal(t, tt.expected, got)
		})
	}
}

// TestAppendMiddlewareByARN checks the ARN tags on DynamoDB and Lambda
// requests that name the table or function by its ARN.
func TestAppendMiddlewareByARN(t *testing.T) {
	const (
		tableARN    = "arn:aws:dynamodb:eu-west-1:123456789012:table/MyTableName"
		functionARN = "arn:aws:lambda:eu-west-1:123456789012:function:my-function"
	)
	for _, tc := range []struct {
		name    string
		call    func(context.Context, aws.Config) error
		tagKey  string
		tagWant string
	}{
		{
			name: "DynamoDB Query",
			call: func(ctx context.Context, cfg aws.Config) error {
				_, err := dynamodb.NewFromConfig(cfg).Query(ctx, &dynamodb.QueryInput{TableName: aws.String(tableARN)})
				return err
			},
			tagKey:  ext.DynamoDBTableARN,
			tagWant: tableARN,
		},
		{
			name: "Lambda Invoke",
			call: func(ctx context.Context, cfg aws.Config) error {
				_, err := lambda.NewFromConfig(cfg).Invoke(ctx, &lambda.InvokeInput{FunctionName: aws.String(functionARN)})
				return err
			},
			tagKey:  ext.LambdaFunctionARN,
			tagWant: functionARN,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			server := mockAWS(200)
			defer server.Close()
			resolver := aws.EndpointResolverFunc(func(_, _ string) (aws.Endpoint, error) {
				return aws.Endpoint{PartitionID: "aws", URL: server.URL, SigningRegion: "eu-west-1"}, nil
			})
			awsCfg := aws.Config{
				Region:           "eu-west-1",
				Credentials:      aws.AnonymousCredentials{},
				EndpointResolver: resolver,
			}
			AppendMiddleware(&awsCfg)

			_ = tc.call(context.Background(), awsCfg)

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, tc.tagWant, spans[0].Tag(tc.tagKey))
		})
	}
}

func TestDynamoDBTableARN(t *testing.T) {
	for _, tc := range []struct {
		tableName string
		want      string
	}{
		{tableName: "arn:aws:dynamodb:eu-west-1:123456789012:table/MyTableName", want: "arn:aws:dynamodb:eu-west-1:123456789012:table/MyTableName"},
		{tableName: "arn:aws-cn:dynamodb:cn-north-1:123456789012:table/MyTableName", want: "arn:aws-cn:dynamodb:cn-north-1:123456789012:table/MyTableName"},
		{tableName: "MyTableName"},
		{tableName: ""},
		{tableName: "arn:aws:dynamodb:eu-west-1:123456789012:table/MyTableName/index/MyIndex"},
		{tableName: "arn:aws:dynamodb:eu-west-1:123456789012:table/"},
		{tableName: "arn:aws:dynamodb:eu-west-1::table/MyTableName"},
		{tableName: "arn:aws:dynamodb::123456789012:table/MyTableName"},
		{tableName: "arn:aws:lambda:eu-west-1:123456789012:table/MyTableName"},
		{tableName: "arn:aws:dynamodb:eu-west-1:123456789012:MyTableName"},
	} {
		t.Run(tc.tableName, func(t *testing.T) {
			assert.Equal(t, tc.want, dynamoDBTableARN(tc.tableName))
		})
	}
}

func TestLambdaFunctionARN(t *testing.T) {
	for _, tc := range []struct {
		functionName string
		want         string
	}{
		{functionName: "arn:aws:lambda:eu-west-1:123456789012:function:my-function", want: "arn:aws:lambda:eu-west-1:123456789012:function:my-function"},
		// The qualifier is kept, as dd-trace-java does.
		{functionName: "arn:aws:lambda:eu-west-1:123456789012:function:my-function:prod", want: "arn:aws:lambda:eu-west-1:123456789012:function:my-function:prod"},
		{functionName: "arn:aws:lambda:eu-west-1:123456789012:function:my-function:7", want: "arn:aws:lambda:eu-west-1:123456789012:function:my-function:7"},
		{functionName: "arn:aws-us-gov:lambda:us-gov-west-1:123456789012:function:my-function", want: "arn:aws-us-gov:lambda:us-gov-west-1:123456789012:function:my-function"},
		// A partial ARN has no partition and region.
		{functionName: "123456789012:function:my-function"},
		{functionName: "my-function"},
		{functionName: "my-function:prod"},
		{functionName: ""},
	} {
		t.Run(tc.functionName, func(t *testing.T) {
			assert.Equal(t, tc.want, lambdaFunctionARN(tc.functionName))
		})
	}
}

func TestPartitionTag(t *testing.T) {
	tests := []struct {
		region    string
		partition string
	}{
		{"us-east-1", "aws"},
		{"eu-west-1", "aws"},
		{"cn-north-1", "aws-cn"},
		{"us-gov-east-1", "aws-us-gov"},
	}

	for _, tt := range tests {
		t.Run(tt.region, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			server := mockAWS(200)
			defer server.Close()

			resolver := aws.EndpointResolverFunc(func(_, _ string) (aws.Endpoint, error) {
				return aws.Endpoint{
					PartitionID:   tt.partition,
					URL:           server.URL,
					SigningRegion: tt.region,
				}, nil
			})

			awsCfg := aws.Config{
				Region:           tt.region,
				Credentials:      aws.AnonymousCredentials{},
				EndpointResolver: resolver,
			}

			AppendMiddleware(&awsCfg)

			sqsClient := sqs.NewFromConfig(awsCfg)
			sqsClient.ListQueues(context.Background(), &sqs.ListQueuesInput{})

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)

			s := spans[0]
			assert.Equal(t, tt.partition, s.Tag(ext.AWSPartition))
			assert.Equal(t, tt.region, s.Tag(ext.AWSRegion))
		})
	}
}

func TestExtractSQSMetadata(t *testing.T) {
	tests := []struct {
		name              string
		queueURL          string
		region            string
		expectedQueueName string
		expectedARN       string
	}{
		{
			name:              "normal URL",
			queueURL:          "https://sqs.us-east-1.amazonaws.com/123456789012/MyQueue",
			region:            "us-east-1",
			expectedQueueName: "MyQueue",
			expectedARN:       "arn:aws:sqs:us-east-1:123456789012:MyQueue",
		},
		{
			name:              "URL with trailing slash",
			queueURL:          "https://sqs.eu-west-1.amazonaws.com/123456789012/MyQueue/",
			region:            "eu-west-1",
			expectedQueueName: "MyQueue",
			expectedARN:       "arn:aws:sqs:eu-west-1:123456789012:MyQueue",
		},
		{
			name:              "China region",
			queueURL:          "https://sqs.cn-north-1.amazonaws.com.cn/123456789012/ChinaQueue",
			region:            "cn-north-1",
			expectedQueueName: "ChinaQueue",
			expectedARN:       "arn:aws-cn:sqs:cn-north-1:123456789012:ChinaQueue",
		},
		{
			name:              "GovCloud region",
			queueURL:          "https://sqs.us-gov-west-1.amazonaws.com/123456789012/GovQueue",
			region:            "us-gov-west-1",
			expectedQueueName: "GovQueue",
			expectedARN:       "arn:aws-us-gov:sqs:us-gov-west-1:123456789012:GovQueue",
		},
		{
			name:              "malformed URL - just slash",
			queueURL:          "/",
			region:            "us-east-1",
			expectedQueueName: "",
			expectedARN:       "",
		},
		{
			name:              "malformed URL - empty",
			queueURL:          "",
			region:            "us-east-1",
			expectedQueueName: "",
			expectedARN:       "",
		},
		{
			name:              "malformed URL - single part",
			queueURL:          "invalidurl",
			region:            "us-east-1",
			expectedQueueName: "",
			expectedARN:       "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			partition := awsPartition(tt.region)
			queueName, arn := extractSQSMetadata(tt.queueURL, tt.region, partition)
			assert.Equal(t, tt.expectedQueueName, queueName)
			assert.Equal(t, tt.expectedARN, arn)
		})
	}
}

// queryStringEnv are the environment variables that change the query string
// in the http.url tag.
var queryStringEnv = []string{
	"DD_TRACE_OBFUSCATION_QUERY_STRING_REGEXP",
	"DD_TRACE_HTTP_URL_QUERY_STRING_DISABLED",
	"DD_TRACE_HTTP_URL_QUERY_STRING_ALLOWLIST",
	"DD_TRACE_HTTP_URL_QUERY_STRING_ALLOWLIST_CLIENT",
	"DD_TRACE_HTTP_URL_QUERY_STRING_ALLOWLIST_SERVER",
}

// setQueryStringEnv sets the query string environment variables to env, and
// unsets the others. It also resets the httptrace configuration, before and
// after the test.
func setQueryStringEnv(t *testing.T, env map[string]string) {
	t.Helper()
	t.Cleanup(httptrace.ResetCfg) // Runs after the environment is restored.
	for _, k := range queryStringEnv {
		t.Setenv(k, "") // Restores the original value at the end of the test.
		if v, ok := env[k]; ok {
			t.Setenv(k, v)
		} else {
			require.NoError(t, os.Unsetenv(k))
		}
	}
	httptrace.ResetCfg()
}

// TestHTTPURLQueryString checks that the query string in the http.url tag is
// obfuscated, and that it is removed when the configured obfuscation regexp is
// not valid.
func TestHTTPURLQueryString(t *testing.T) {
	for _, tc := range []struct {
		name  string
		env   map[string]string
		check func(t *testing.T, server *httptest.Server, url string)
	}{
		{
			name: "obfuscated",
			check: func(t *testing.T, server *httptest.Server, url string) {
				assert.Contains(t, url, "<redacted>")
			},
		},
		{
			name: "invalid regexp fails closed",
			env:  map[string]string{"DD_TRACE_OBFUSCATION_QUERY_STRING_REGEXP": `(?<=x)a`},
			check: func(t *testing.T, server *httptest.Server, url string) {
				assert.Equal(t, server.URL+"/MyBucketName", url)
			},
		},
		{
			// DD_TRACE_HTTP_URL_QUERY_STRING_DISABLED only applies to server spans.
			name: "query string disabled for server spans",
			env:  map[string]string{"DD_TRACE_HTTP_URL_QUERY_STRING_DISABLED": "true"},
			check: func(t *testing.T, server *httptest.Server, url string) {
				assert.Contains(t, url, "<redacted>")
			},
		},
		{
			name: "client allowlist",
			env: map[string]string{
				"DD_TRACE_HTTP_URL_QUERY_STRING_ALLOWLIST_CLIENT": "list-type",
				"DD_TRACE_HTTP_URL_QUERY_STRING_ALLOWLIST_SERVER": "continuation-token",
			},
			check: func(t *testing.T, server *httptest.Server, url string) {
				assert.Equal(t, server.URL+"/MyBucketName?list-type=2", url)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setQueryStringEnv(t, tc.env)

			mt := mocktracer.Start()
			defer mt.Stop()

			var gotQuery string
			server := httptest.NewServer(http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) {
					gotQuery = r.URL.RawQuery
					w.Header().Set("X-Amz-RequestId", "test_req")
					w.WriteHeader(200)
					w.Write([]byte(`{}`))
				}))
			defer server.Close()

			resolver := aws.EndpointResolverFunc(func(_, _ string) (aws.Endpoint, error) {
				return aws.Endpoint{
					PartitionID:   "aws",
					URL:           server.URL,
					SigningRegion: "eu-west-1",
				}, nil
			})
			awsCfg := aws.Config{
				Region:           "eu-west-1",
				Credentials:      aws.AnonymousCredentials{},
				EndpointResolver: resolver,
			}
			AppendMiddleware(&awsCfg)

			s3Client := s3.NewFromConfig(awsCfg, func(o *s3.Options) { o.UsePathStyle = true })
			s3Client.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{
				Bucket:            aws.String("MyBucketName"),
				ContinuationToken: aws.String("supersecret"),
			})

			// The outgoing request is not changed.
			assert.Contains(t, gotQuery, "supersecret")
			spans := mt.FinishedSpans()
			require.NotEmpty(t, spans)
			url, _ := spans[0].Tag(ext.HTTPURL).(string)
			assert.NotContains(t, url, "supersecret")
			tc.check(t, server, url)
		})
	}
}

func TestS3SpanPointers(t *testing.T) {
	bucket, key := aws.String("some-bucket"), aws.String("some-key.data")
	for _, tc := range []struct {
		name string
		call func(*s3.Client) error
		want bool
	}{
		{name: "PutObject", want: true, call: func(c *s3.Client) error {
			_, err := c.PutObject(context.Background(), &s3.PutObjectInput{Bucket: bucket, Key: key})
			return err
		}},
		{name: "CopyObject", want: true, call: func(c *s3.Client) error {
			_, err := c.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: bucket, Key: key, CopySource: aws.String("other/key")})
			return err
		}},
		{name: "CompleteMultipartUpload", want: true, call: func(c *s3.Client) error {
			_, err := c.CompleteMultipartUpload(context.Background(), &s3.CompleteMultipartUploadInput{Bucket: bucket, Key: key, UploadId: aws.String("id")})
			return err
		}},
		{name: "GetObject", call: func(c *s3.Client) error {
			_, err := c.GetObject(context.Background(), &s3.GetObjectInput{Bucket: bucket, Key: key})
			return err
		}},
		{name: "HeadObject", call: func(c *s3.Client) error {
			_, err := c.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: bucket, Key: key})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Header.Get("X-Amz-Copy-Source") != "":
					w.Write([]byte(`<CopyObjectResult><ETag>"ab12ef34"</ETag></CopyObjectResult>`))
				case r.Method == http.MethodPost:
					w.Write([]byte(`<CompleteMultipartUploadResult><ETag>"ab12ef34"</ETag></CompleteMultipartUploadResult>`))
				default:
					w.Header().Set("ETag", `"ab12ef34"`)
				}
			}))
			defer server.Close()

			awsCfg := aws.Config{
				Region:       "eu-west-1",
				Credentials:  aws.AnonymousCredentials{},
				BaseEndpoint: aws.String(server.URL),
			}
			AppendMiddleware(&awsCfg)
			require.NoError(t, tc.call(s3.NewFromConfig(awsCfg, func(o *s3.Options) { o.UsePathStyle = true })))

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			if !tc.want {
				assert.Empty(t, spans[0].Links())
				return
			}
			require.Len(t, spans[0].Links(), 1)
			// Hash of some-bucket, some-key.data and ab12ef34 in the span pointer rules.
			assert.Equal(t, "e721375466d4116ab551213fdea08413", spans[0].Links()[0].Attributes["ptr.hash"])
		})
	}
}

type rewriteS3Destination struct {
	bucket, key *string
}

func (r rewriteS3Destination) BeforeSerialization(_ context.Context, in *smithyhttp.InterceptorContext) error {
	params := in.Input.(*s3.PutObjectInput)
	params.Bucket, params.Key = r.bucket, r.key
	return nil
}

func (r rewriteS3Destination) AfterDeserialization(_ context.Context, in *smithyhttp.InterceptorContext) error {
	in.Input.(*s3.PutObjectInput).Key = nil // as a redacting interceptor would
	return nil
}

func TestS3SpanPointersInterceptor(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", `"ab12ef34"`)
	}))
	defer server.Close()

	awsCfg := aws.Config{
		Region:       "eu-west-1",
		Credentials:  aws.AnonymousCredentials{},
		BaseEndpoint: aws.String(server.URL),
	}
	awsCfg.Interceptors.AddBeforeSerialization(rewriteS3Destination{aws.String("some-bucket"), aws.String("some-key.data")})
	awsCfg.Interceptors.AddAfterDeserialization(rewriteS3Destination{})
	AppendMiddleware(&awsCfg)
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) { o.UsePathStyle = true })
	_, err := client.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String("original"), Key: aws.String("original")})
	require.NoError(t, err)

	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)
	require.Len(t, spans[0].Links(), 1)
	// Hash of the rewritten destination: some-bucket, some-key.data and ab12ef34.
	assert.Equal(t, "e721375466d4116ab551213fdea08413", spans[0].Links()[0].Attributes["ptr.hash"])
}

func TestRedactURLQuery(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		url  url.URL
		want string
	}{
		{name: "raw query", url: url.URL{Scheme: "https", Host: "h", Path: "/p", RawQuery: "token=secret&a=1"}, want: "https://h/p?<redacted>&a=1"},
		{name: "opaque query", url: url.URL{Scheme: "https", Opaque: "//h/p?token=secret", RawQuery: "a=1"}, want: "https://h/p?<redacted>&a=1"},
		{name: "opaque query fails closed", env: map[string]string{"DD_TRACE_OBFUSCATION_QUERY_STRING_REGEXP": `(?<=x)a`}, url: url.URL{Scheme: "https", Opaque: "//h/p?token=secret"}, want: "https://h/p"},
		{name: "opaque user information", url: url.URL{Scheme: "https", Opaque: "//user:password@h/p?a=1"}, want: "https://h/p?a=1"},
		{name: "opaque user information without path", url: url.URL{Scheme: "https", Opaque: "//user:password@h"}, want: "https://h"},
		{name: "force query", url: url.URL{Scheme: "https", Host: "h", Path: "/p", ForceQuery: true}, want: "https://h/p"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setQueryStringEnv(t, tc.env)
			u := tc.url
			redactURLQuery(&u)
			assert.Equal(t, tc.want, u.String())
		})
	}
}

func TestTracedOnce(t *testing.T) {
	autoInstrumented := func(cfg *aws.Config) { cfg.APIOptions = APIOptionsWithTracing(cfg.APIOptions) }
	user := func(service string) func(cfg *aws.Config) {
		return func(cfg *aws.Config) { AppendMiddleware(cfg, WithService(service)) }
	}

	tests := []struct {
		name    string
		apply   []func(*aws.Config)
		service string
	}{
		{name: "auto-instrumented", apply: []func(*aws.Config){autoInstrumented}, service: "aws.SQS"},
		{name: "auto-instrumented twice", apply: []func(*aws.Config){autoInstrumented, autoInstrumented}, service: "aws.SQS"},
		{name: "auto-instrumented then user", apply: []func(*aws.Config){autoInstrumented, user("first")}, service: "first"},
		{name: "user then auto-instrumented", apply: []func(*aws.Config){user("first"), autoInstrumented}, service: "first"},
		{name: "user twice", apply: []func(*aws.Config){user("first"), user("second")}, service: "first"},
		{name: "auto-instrumented then users", apply: []func(*aws.Config){autoInstrumented, user("first"), user("second")}, service: "first"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			server := mockAWS(200)
			defer server.Close()

			awsCfg := aws.Config{
				Region:       "eu-west-1",
				Credentials:  aws.AnonymousCredentials{},
				BaseEndpoint: aws.String(server.URL),
			}
			for _, apply := range tt.apply {
				apply(&awsCfg)
			}

			_, err := sqs.NewFromConfig(awsCfg).ListQueues(context.Background(), &sqs.ListQueuesInput{})
			require.NoError(t, err)

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, tt.service, spans[0].Tag(ext.ServiceName))
		})
	}
}

func TestAPIOptionsWithTracingCopies(t *testing.T) {
	noop := func(*middleware.Stack) error { return nil }
	opts := make([]func(*middleware.Stack) error, 1, 10)
	opts[0] = noop

	traced := APIOptionsWithTracing(opts)
	require.Greater(t, len(traced), len(opts))

	// Appending to the caller's slice must not overwrite the traced one.
	_ = append(opts, nil)
	for i, fn := range traced {
		assert.NotNil(t, fn, "option %d", i)
	}
}

func TestDeduplicateOnlyOwnMiddleware(t *testing.T) {
	tm := newTraceMiddleware(prepConfig(), false)
	add := []func(*middleware.Stack) error{tm.initTraceMiddleware, tm.startTraceMiddleware, tm.deserializeTraceMiddleware}
	count := func(ids []string, id string) int {
		n := 0
		for _, got := range ids {
			if got == id {
				n++
			}
		}
		return n
	}

	t.Run("ours twice", func(t *testing.T) {
		stack := middleware.NewStack("test", nil)
		for _, fn := range append(add, add...) {
			require.NoError(t, fn(stack))
		}
		assert.Equal(t, 1, count(stack.Initialize.List(), initTraceMiddlewareID))
		assert.Equal(t, 1, count(stack.Initialize.List(), startTraceMiddlewareID))
		assert.Equal(t, 1, count(stack.Deserialize.List(), deserializeTraceMiddlewareID))
	})

	// A foreign middleware that happens to use one of our IDs must not be
	// mistaken for ours: ours is still added next to it.
	t.Run("foreign with the same IDs", func(t *testing.T) {
		passInit := func(id string) middleware.InitializeMiddleware {
			return middleware.InitializeMiddlewareFunc(id, func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
				return next.HandleInitialize(ctx, in)
			})
		}
		stack := middleware.NewStack("test", nil)
		require.NoError(t, stack.Initialize.Add(passInit(initTraceMiddlewareID), middleware.Before))
		require.NoError(t, stack.Initialize.Add(passInit(startTraceMiddlewareID), middleware.After))
		require.NoError(t, stack.Deserialize.Add(middleware.DeserializeMiddlewareFunc(deserializeTraceMiddlewareID, func(ctx context.Context, in middleware.DeserializeInput, next middleware.DeserializeHandler) (middleware.DeserializeOutput, middleware.Metadata, error) {
			return next.HandleDeserialize(ctx, in)
		}), middleware.After))
		for _, fn := range add {
			require.NoError(t, fn(stack))
		}
		assert.Equal(t, 2, count(stack.Initialize.List(), initTraceMiddlewareID))
		assert.Equal(t, 2, count(stack.Initialize.List(), startTraceMiddlewareID))
		assert.Equal(t, 2, count(stack.Deserialize.List(), deserializeTraceMiddlewareID))
	})
}
