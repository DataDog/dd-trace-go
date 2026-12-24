// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024 Datadog, Inc.

package telemetry

import (
	"context"
	"errors"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/puzpuzpuz/xsync/v4"

	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry/internal/knownmetrics"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry/internal/mapper"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry/internal/transport"
)

// NewClient creates a new telemetry client with the given service, environment, and version and config.
func NewClient(service, env, version string, config ClientConfig) (Client, error) {
	if service == "" {
		return nil, errors.New("service name must not be empty")
	}

	config = defaultConfig(config)
	if err := config.validateConfig(); err != nil {
		return nil, err
	}

	return newClient(internal.TracerConfig{Service: service, Env: env, Version: version}, config)
}

func newClient(tracerConfig internal.TracerConfig, config ClientConfig) (*client, error) {
	writerConfig, err := newWriterConfig(config, tracerConfig)
	if err != nil {
		return nil, err
	}

	writer, err := internal.NewWriter(writerConfig)
	if err != nil {
		return nil, err
	}

	client := &client{
		tracerConfig: tracerConfig,
		writer:       writer,
		clientConfig: config,
		payloadQueue: internal.NewRingQueue[transport.Payload](config.PayloadQueueSize),

		dependencies: dependencies{
			DependencyLoader: config.DependencyLoader,
		},
		metrics: metrics{
			store:         xsync.NewMap[metricKey, metricHandle](xsync.WithPresize(knownmetrics.SizeWithFilter(func(decl knownmetrics.Declaration) bool { return decl.Type != transport.DistMetric }))),
			skipAllowlist: config.Debug,
		},
		distributions: distributions{
			store:         xsync.NewMap[metricKey, *distribution](xsync.WithPresize(knownmetrics.SizeWithFilter(func(decl knownmetrics.Declaration) bool { return decl.Type == transport.DistMetric }))),
			pool:          internal.NewSyncPool(func() []float64 { return make([]float64, config.DistributionsSize.Min) }),
			skipAllowlist: config.Debug,
			queueSize:     config.DistributionsSize,
		},
		appEndpoints: appEndpoints{isFirst: true},
		backend:      newLoggerBackend(config.MaxDistinctLogs),
	}

	client.flushMapper = mapper.NewDefaultMapper(config.HeartbeatInterval, config.ExtendedHeartbeatInterval, client.configuration.All)

	client.dataSources = append(client.dataSources,
		&client.integrations,
		&client.products,
		&client.configuration,
		&client.dependencies,
		&client.appEndpoints,
	)

	if config.LogsEnabled {
		client.dataSources = append(client.dataSources, client.backend)
	}

	if config.MetricsEnabled {
		client.dataSources = append(client.dataSources, &client.metrics, &client.distributions)
	}

	client.flushTicker = internal.NewTicker(client.Flush, config.FlushInterval)

	return client, nil
}

// dataSources is where the data that will be flushed is coming from. I.e metrics, logs, configurations, etc.
type dataSource interface {
	Payload() transport.Payload
}

type client struct {
	tracerConfig internal.TracerConfig
	clientConfig ClientConfig

	// Data sources
	dataSources   []dataSource
	integrations  integrations
	products      products
	configuration configuration
	dependencies  dependencies
	backend       *loggerBackend
	metrics       metrics
	distributions distributions
	appEndpoints  appEndpoints

	// flushMapper is the transformer to use for the next flush on the gathered bodies on this tick
	flushMapper   mapper.Mapper
	flushMapperMu sync.Mutex

	// flushTicker is the ticker that triggers a call to client.Flush every flush interval
	flushTicker *internal.Ticker
	// startFlushDone is closed when the app-started flush goroutine returns.
	// It stays nil until StartApp marks that flush pending, so a Close before
	// StartApp never waits.
	startFlushMu           sync.Mutex
	startFlushDone         chan struct{}
	startFlushReservations int
	// startFlushClaimed reports that the installed winner owns startFlushDone.
	startFlushClaimed bool
	// flushMu is used to ensure that only one flush is happening at a time
	flushMu sync.Mutex
	// appClosingSent reports that the app-closing event was delivered. Later
	// flushes send nothing, so no payload follows app-closing.
	appClosingSent bool // guarded by flushMu

	// writer is the writer to use to send the payloads to the backend or the agent
	writer internal.Writer

	// payloadQueue is used when we cannot flush previously built payload for multiple reasons.
	payloadQueue *internal.RingQueue[transport.Payload]

	// flushTickerFuncs are functions that are called just before flushing the data to the backend.
	flushTickerFuncs   []func(Client)
	flushTickerFuncsMu sync.Mutex
}

func (c *client) Log(record Record, options ...LogOption) {
	if !c.clientConfig.LogsEnabled {
		return
	}

	c.backend.Add(record, options...)
}

func (c *client) MarkIntegrationAsLoaded(integration Integration) {
	c.integrations.Add(integration)
}

func (c *client) Count(namespace Namespace, name string, tags []string) MetricHandle {
	if !c.clientConfig.MetricsEnabled {
		return noopMetricHandle{}
	}
	return c.metrics.LoadOrStore(namespace, transport.CountMetric, name, tags)
}

func (c *client) Rate(namespace Namespace, name string, tags []string) MetricHandle {
	if !c.clientConfig.MetricsEnabled {
		return noopMetricHandle{}
	}
	return c.metrics.LoadOrStore(namespace, transport.RateMetric, name, tags)
}

func (c *client) Gauge(namespace Namespace, name string, tags []string) MetricHandle {
	if !c.clientConfig.MetricsEnabled {
		return noopMetricHandle{}
	}
	return c.metrics.LoadOrStore(namespace, transport.GaugeMetric, name, tags)
}

func (c *client) Distribution(namespace Namespace, name string, tags []string) MetricHandle {
	if !c.clientConfig.MetricsEnabled {
		return noopMetricHandle{}
	}
	return c.distributions.LoadOrStore(namespace, name, tags)
}

func (c *client) ProductStarted(product Namespace) {
	c.products.Add(product, true, nil)
}

func (c *client) ProductStopped(product Namespace) {
	c.products.Add(product, false, nil)
}

func (c *client) ProductStartError(product Namespace, err error) {
	c.products.Add(product, false, err)
}

func (c *client) RegisterAppConfig(key string, value any, origin Origin) {
	c.configuration.Add(Configuration{Name: key, Value: value, Origin: origin})
}

func (c *client) RegisterAppConfigs(kvs ...Configuration) {
	for _, value := range kvs {
		c.configuration.Add(value)
	}
}

func (c *client) AddFlushTicker(f func(Client)) {
	c.flushTickerFuncsMu.Lock()
	defer c.flushTickerFuncsMu.Unlock()
	c.flushTickerFuncs = append(c.flushTickerFuncs, f)
}

func (c *client) callFlushTickerFuncs() {
	c.flushTickerFuncsMu.Lock()
	defer c.flushTickerFuncsMu.Unlock()

	for _, f := range c.flushTickerFuncs {
		f(c)
	}
}

func (c *client) Config() ClientConfig {
	return c.clientConfig
}

func (c *client) RegisterAppEndpoint(opName string, resName string, attrs AppEndpointAttributes) {
	c.appEndpoints.Add(opName, resName, attrs)
}

// Flush sends all the data sources before calling flush
// This function is called by the flushTicker so it should not panic, or it will crash the whole customer application.
// If a panic occurs, we stop the telemetry and log the error.
func (c *client) Flush() {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		if err, ok := r.(error); ok {
			log.Warn("panic while flushing telemetry data, stopping telemetry: %s", err.Error())
		} else {
			log.Warn("panic while flushing telemetry data, stopping telemetry!")
		}
		// Turn telemetry off only if c is still the global client. A retired
		// client must not turn off the client that replaced it.
		if old := disableGlobalClient(c); old != nil {
			// Close joins the goroutine that runs this Flush, so Close must not
			// run here. A new goroutine closes the client after this Flush
			// returns, which is also when the ticker goroutine can exit.
			go old.Close()
		}
	}()

	// We call the flushTickerFuncs before flushing the data for data sources
	c.callFlushTickerFuncs()

	payloads := make([]transport.Payload, 0, 8)
	for _, ds := range c.dataSources {
		if payload := ds.Payload(); payload != nil {
			payloads = append(payloads, payload)
		}
	}

	nbBytes, err := c.flush(payloads)
	if err != nil {
		// We check if the failure is about telemetry or appsec data to log the error at the right level
		var dependenciesFound bool
		for _, payload := range payloads {
			if payload.RequestType() == transport.RequestTypeAppDependenciesLoaded {
				dependenciesFound = true
				break
			}
		}
		if dependenciesFound {
			if errors.Is(err, context.Canceled) {
				log.Debug("appsec: error while flushing SCA Security Data: %s", err.Error())
			} else {
				log.Warn("appsec: error while flushing SCA Security Data: %s", err.Error())
			}
		} else {
			log.Debug("telemetry: error while flushing telemetry data: %s", err.Error())
		}

		return
	}

	if c.clientConfig.Debug {
		log.Debug("telemetry: flushed %d bytes of data", nbBytes)
	}
}

// containsAppClosing reports whether payload carries the app-closing event,
// alone or inside a message batch.
func containsAppClosing(payload transport.Payload) bool {
	switch p := payload.(type) {
	case transport.AppClosing:
		return true
	case transport.MessageBatch:
		for _, m := range p {
			if m.RequestType == transport.RequestTypeAppClosing {
				return true
			}
		}
	}
	return false
}

func (c *client) transform(payloads []transport.Payload) []transport.Payload {
	c.flushMapperMu.Lock()
	defer c.flushMapperMu.Unlock()
	payloads, c.flushMapper = c.flushMapper.Transform(payloads)
	return payloads
}

// flush sends all the data sources to the writer after having sent them through the [transform] function.
// It returns the amount of bytes sent to the writer.
func (c *client) flush(payloads []transport.Payload) (int, error) {
	c.flushMu.Lock()
	defer c.flushMu.Unlock()
	if c.appClosingSent {
		return 0, nil
	}
	payloads = c.transform(payloads)

	if c.payloadQueue.IsEmpty() && len(payloads) == 0 {
		return 0, nil
	}

	emptyQueue := c.payloadQueue.IsEmpty()
	// We enqueue the new payloads to preserve the order of the payloads
	c.payloadQueue.Enqueue(payloads...)
	payloads = c.payloadQueue.Flush()

	var (
		nbBytes        int
		speedIncreased bool
		failedCalls    []internal.EndpointRequestResult
	)

	for i, payload := range payloads {
		results, err := c.writer.Flush(payload)
		c.computeFlushMetrics(results, err)
		if err != nil {
			// We stop flushing when we encounter a fatal error, put the bodies in the queue and return the error
			if results[len(results)-1].StatusCode == 413 { // If the payload is too large we have no way to divide it, we can only skip it...
				log.Warn("telemetry: tried sending a payload that was too large, dropping it")
				continue
			}
			c.payloadQueue.Enqueue(payloads[i:]...)
			return nbBytes, err
		}

		failedCalls = append(failedCalls, results[:len(results)-1]...)
		successfulCall := results[len(results)-1]
		if containsAppClosing(payload) {
			// A retried app-closing can sit in the queue ahead of newer
			// payloads. Drop them, so nothing follows app-closing.
			c.appClosingSent = true
			nbBytes += successfulCall.PayloadByteSize
			break
		}

		if successfulCall.RequestAttempted && !speedIncreased && successfulCall.PayloadByteSize > c.clientConfig.EarlyFlushPayloadSize {
			// We increase the speed of the flushTicker to try to flush the remaining bodies faster as we are at risk of sending too large bodies to the backend
			c.flushTicker.CanIncreaseSpeed()
			speedIncreased = true
		}

		nbBytes += successfulCall.PayloadByteSize
	}

	if emptyQueue && !speedIncreased { // If we did not send a very big payload, and we have no payloads
		c.flushTicker.CanDecreaseSpeed()
	}

	if len(failedCalls) > 0 {
		var errs []error
		for _, call := range failedCalls {
			errs = append(errs, call.Error)
		}
		log.Debug("telemetry: non-fatal error(s) while flushing telemetry data: %v", errors.Join(errs...).Error())
	}

	return nbBytes, nil
}

// computeFlushMetrics computes and submits the metrics for the flush operation using the output from the writer.Flush method.
// It will submit the number of requests, responses, errors, the number of bytes sent and the duration of the call that was successful.
func (c *client) computeFlushMetrics(results []internal.EndpointRequestResult, reason error) {
	if !c.clientConfig.internalMetricsEnabled {
		return
	}

	indexToEndpoint := func(i int) string {
		if i == 0 && c.clientConfig.AgentURL != "" {
			return "agent"
		}
		return "agentless"
	}

	for i, result := range results {
		if !result.RequestAttempted {
			continue
		}
		endpoint := "endpoint:" + indexToEndpoint(i)
		c.Count(transport.NamespaceTelemetry, "telemetry_api.requests", []string{endpoint}).Submit(1)
		if result.StatusCode != 0 {
			c.Count(transport.NamespaceTelemetry, "telemetry_api.responses", []string{endpoint, "status_code:" + strconv.Itoa(result.StatusCode)}).Submit(1)
		}

		if result.Error != nil {
			typ := "type:network"
			if os.IsTimeout(result.Error) {
				typ = "type:timeout"
			}
			if _, ok := errors.AsType[*internal.WriterStatusCodeError](result.Error); ok {
				typ = "type:status_code"
			}
			c.Count(transport.NamespaceTelemetry, "telemetry_api.errors", []string{endpoint, typ}).Submit(1)
		}
	}

	if len(results) == 0 {
		return
	}

	if !results[len(results)-1].RequestAttempted {
		return
	}

	if reason != nil {
		return
	}

	successfulCall := results[len(results)-1]
	endpoint := "endpoint:" + indexToEndpoint(len(results)-1)
	c.Distribution(transport.NamespaceTelemetry, "telemetry_api.bytes", []string{endpoint}).Submit(float64(successfulCall.PayloadByteSize))
	c.Distribution(transport.NamespaceTelemetry, "telemetry_api.ms", []string{endpoint}).Submit(float64(successfulCall.CallDuration.Milliseconds()))
}

func (c *client) AppStart() {
	c.flushMapperMu.Lock()
	defer c.flushMapperMu.Unlock()
	c.flushMapper = mapper.NewAppStartedMapper(c.flushMapper)
}

func (c *client) AppStop() {
	c.flushMapperMu.Lock()
	defer c.flushMapperMu.Unlock()
	c.flushMapper = mapper.NewAppClosingMapper(c.flushMapper)
}

// markStartFlushPending records that an app-started flush is about to run
// and returns the channel that the flush goroutine closes when it returns.
// Close joins the flush through that channel. The channel exists before the
// client becomes globally visible, so a close that races the installation
// still observes it. Concurrent StartApp calls on the same client share one
// channel, so a losing call cannot replace the channel of the winner. A nil
// result means another client became visible before the marker was recorded.
func (c *client) markStartFlushPending() chan struct{} {
	c.startFlushMu.Lock()
	defer c.startFlushMu.Unlock()
	if GlobalClient() != nil {
		return nil
	}
	if c.startFlushDone == nil {
		c.startFlushDone = make(chan struct{})
		c.startFlushClaimed = false
	}
	c.startFlushReservations++
	return c.startFlushDone
}

// claimStartFlush records that done belongs to the client published by the
// winning start attempt. It runs before publication so a losing same-client
// attempt cannot clear the winner's shared marker.
func (c *client) claimStartFlush(done chan struct{}) bool {
	c.startFlushMu.Lock()
	defer c.startFlushMu.Unlock()
	if c.startFlushDone != done || c.startFlushReservations == 0 {
		return false
	}
	c.startFlushReservations--
	c.startFlushClaimed = true
	return true
}

// completeUnclaimedStartFlush releases a losing attempt's marker reservation.
// The marker remains pending while another attempt can still claim it or a
// same-client winner owns it.
func (c *client) completeUnclaimedStartFlush(done chan struct{}) {
	c.startFlushMu.Lock()
	defer c.startFlushMu.Unlock()
	if c.startFlushDone != done || c.startFlushReservations == 0 {
		return
	}
	c.startFlushReservations--
	if c.startFlushReservations != 0 || c.startFlushClaimed {
		return
	}
	c.startFlushDone = nil
	close(done)
}

// completeStartFlush clears and closes done when the winning flush returns.
func (c *client) completeStartFlush(done chan struct{}) {
	c.startFlushMu.Lock()
	defer c.startFlushMu.Unlock()
	if c.startFlushDone != done {
		return
	}
	c.startFlushDone = nil
	c.startFlushReservations = 0
	c.startFlushClaimed = false
	close(done)
}

func (c *client) Close() error {
	c.flushTicker.Stop()
	c.joinBounded(c.flushTicker.Done(), "the ticker flush")

	c.startFlushMu.Lock()
	done := c.startFlushDone
	c.startFlushMu.Unlock()
	if done == nil {
		return nil
	}
	c.joinBounded(done, "the app-started flush")
	return nil
}

// flushDeliveryGrace is how long Close allows an in-flight flush to deliver
// before canceling it.
const flushDeliveryGrace = 2 * time.Second

// joinBounded gives a flush a fixed delivery grace before canceling its
// requests. Callers close idle HTTP connections right after Close returns,
// and a flush still in flight at that point leaves its connection orphaned in
// the idle pool until the transport IdleConnTimeout elapses.
//
// A canceled request closes its connection, so no orphan remains. A Close
// called from inside the flush, such as from a flush ticker callback, is not
// released by the cancel, because the flush waits for that caller. The second
// bounded wait below lets that Close return.
func (c *client) joinBounded(done <-chan struct{}, what string) {
	select {
	case <-done:
		return
	case <-time.After(flushDeliveryGrace):
	}
	c.writer.Cancel()
	log.Debug("telemetry: %s did not finish within %s of Close; canceled it", what, flushDeliveryGrace)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		// The flush did not unwind after the cancel. Leave it; the cancel
		// prevents any new request from this client. The caller closes idle
		// connections when this returns, but the late request can return its
		// connection to the idle pool afterwards. Close them again when the
		// flush ends.
		log.Debug("telemetry: %s did not unwind after the cancel; Close continues without it", what)
		go func() {
			<-done
			c.closeIdleConnections()
		}()
	}
}

// closeIdleConnections closes the idle connections of the configured HTTP
// client. The writer copies that client but keeps its transport, so this
// reaches the pool the writer uses.
func (c *client) closeIdleConnections() {
	if c.clientConfig.HTTPClient != nil {
		c.clientConfig.HTTPClient.CloseIdleConnections()
	}
}
