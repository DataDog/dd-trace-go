// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package kafka // import "github.com/DataDog/dd-trace-go/contrib/segmentio/kafka-go/v2"

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/DataDog/dd-trace-go/contrib/segmentio/kafka-go/v2/internal/tracing"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	_ "github.com/DataDog/dd-trace-go/v2/instrumentation" // Blank import to pass TestIntegrationEnabled test

	"github.com/segmentio/kafka-go"
)

// A Reader wraps a kafka.Reader.
type Reader struct {
	*kafka.Reader
	tracer     *tracing.Tracer
	prev       *tracer.Span
	closeAsync []func() // async jobs to cancel and wait for on Close
}

// NewReader calls kafka.NewReader and wraps the resulting Consumer.
func NewReader(conf kafka.ReaderConfig, opts ...Option) *Reader {
	return WrapReader(kafka.NewReader(conf), opts...)
}

// WrapReader wraps a kafka.Reader so that any consumed events are traced.
func WrapReader(c *kafka.Reader, opts ...Option) *Reader {
	wrapped := &Reader{
		Reader: c,
	}
	cfg := readerKafkaConfig(c)
	wrapped.tracer = tracing.NewTracer(cfg, opts...)
	tracing.Logger().Debug("contrib/segmentio/kafka-go/kafka: Wrapping Reader: %#v", wrapped.tracer)
	if c.Config().Brokers == nil || !wrapped.tracer.DSMEnabled() {
		return wrapped
	}
	wrapped.closeAsync = append(wrapped.closeAsync, startFetchClusterID(wrapped.tracer, cfg.BootstrapServers))
	return wrapped
}

// Close calls the underlying Reader.Close and if polling is enabled, finishes
// any remaining span.
func (r *Reader) Close() error {
	for _, stop := range r.closeAsync {
		stop()
	}
	err := r.Reader.Close()
	if r.prev != nil {
		r.prev.Finish()
		r.prev = nil
	}
	return err
}

// ReadMessage polls the consumer for a message. Message will be traced.
func (r *Reader) ReadMessage(ctx context.Context) (kafka.Message, error) {
	if r.prev != nil {
		r.prev.Finish()
		r.prev = nil
	}
	msg, err := r.Reader.ReadMessage(traceMark(ctx, r.Reader))
	if err != nil {
		return kafka.Message{}, err
	}
	tMsg := wrapMessage(&msg)
	r.prev = r.tracer.StartConsumeSpan(ctx, tMsg)
	r.tracer.SetConsumeDSMCheckpoint(tMsg)
	return msg, nil
}

// FetchMessage reads and returns the next message from the reader. Message will be traced.
func (r *Reader) FetchMessage(ctx context.Context) (kafka.Message, error) {
	if r.prev != nil {
		r.prev.Finish()
		r.prev = nil
	}
	msg, err := r.Reader.FetchMessage(traceMark(ctx, r.Reader))
	if err != nil {
		return msg, err
	}
	tMsg := wrapMessage(&msg)
	r.prev = r.tracer.StartConsumeSpan(ctx, tMsg)
	r.tracer.SetConsumeDSMCheckpoint(tMsg)
	return msg, nil
}

// Writer wraps a kafka.Writer with tracing config data
type KafkaWriter struct {
	*kafka.Writer
	tracer     *tracing.Tracer
	closeAsync []func() // async jobs to cancel and wait for on Close
}

// NewWriter calls kafka.NewWriter and wraps the resulting Producer.
func NewWriter(conf kafka.WriterConfig, opts ...Option) *KafkaWriter {
	return WrapWriter(kafka.NewWriter(conf), opts...)
}

// WrapWriter wraps a kafka.Writer so requests are traced.
func WrapWriter(w *kafka.Writer, opts ...Option) *KafkaWriter {
	writer := &KafkaWriter{
		Writer: w,
	}
	cfg := writerKafkaConfig(w)
	addr := cfg.BootstrapServers
	writer.tracer = tracing.NewTracer(cfg, opts...)
	tracing.Logger().Debug("contrib/segmentio/kafka-go: Wrapping Writer: %#v", writer.tracer)
	if addr == "" || !writer.tracer.DSMEnabled() {
		return writer
	}
	writer.closeAsync = append(writer.closeAsync, startFetchClusterID(writer.tracer, cfg.BootstrapServers))
	return writer
}

func readerKafkaConfig(r *kafka.Reader) tracing.KafkaConfig {
	cfg := tracing.KafkaConfig{}
	if brokers := r.Config().Brokers; brokers != nil {
		cfg.BootstrapServers = strings.Join(brokers, ",")
	}
	if r.Config().GroupID != "" {
		cfg.ConsumerGroupID = r.Config().GroupID
	}
	return cfg
}

func writerKafkaConfig(w *kafka.Writer) tracing.KafkaConfig {
	cfg := tracing.KafkaConfig{}
	if w.Addr != nil {
		cfg.BootstrapServers = w.Addr.String()
	}
	return cfg
}

func startFetchClusterID(tr *tracing.Tracer, bootstrapServers string) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		client := &kafka.Client{Addr: kafka.TCP(strings.Split(bootstrapServers, ",")...)}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		resp, err := client.Metadata(ctx, &kafka.MetadataRequest{})
		if err != nil {
			if ctx.Err() == context.Canceled {
				return
			}
			tracing.Logger().Warn("contrib/segmentio/kafka-go: failed to fetch Kafka cluster ID: %s", err)
			return
		}
		tr.SetClusterID(resp.ClusterID)
	}()
	return func() {
		cancel()
		<-done
	}
}

// Close calls the underlying Writer.Close.
func (w *KafkaWriter) Close() error {
	for _, stop := range w.closeAsync {
		stop()
	}
	return w.Writer.Close()
}

// WriteMessages calls kafka-go.Writer.WriteMessages and traces the requests.
func (w *KafkaWriter) WriteMessages(ctx context.Context, msgs ...kafka.Message) error {
	// although there's only one call made to the SyncProducer, the messages are
	// treated individually, so we create a span for each one
	spans := make([]*tracer.Span, len(msgs))
	for i := range msgs {
		tMsg := wrapMessage(&msgs[i])
		tWriter := wrapTracingWriter(w.Writer)
		spans[i] = w.tracer.StartProduceSpan(ctx, tWriter, tMsg)
		w.tracer.SetProduceDSMCheckpoint(tMsg, tWriter)
	}
	err := w.Writer.WriteMessages(traceMark(ctx, w.Writer), msgs...)
	for i, span := range spans {
		w.tracer.FinishProduceSpan(span, msgs[i].Partition, msgs[i].Offset, messageError(err, len(msgs), i))
	}
	return err
}

// messageError returns the error of message i in a batch of n messages, given
// the error of the write. kafka-go reports a partial failure as
// kafka.WriteErrors, with one entry per message that is nil for the messages it
// wrote. Any other error applies to the whole batch.
func messageError(err error, n, i int) error {
	var werrs kafka.WriteErrors
	if errors.As(err, &werrs) && len(werrs) == n {
		return werrs[i]
	}
	return err
}
