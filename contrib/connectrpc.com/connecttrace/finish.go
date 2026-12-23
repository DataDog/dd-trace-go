// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package connecttrace

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/runtime/protoimpl"
)

// notModifiedStatus is the http.status_code of a not-modified response; like other HTTP
// integrations, it is a string.
var notModifiedStatus = strconv.Itoa(http.StatusNotModified)

// FinishMode selects which outcomes a finishing span treats as non-errors, and which code it
// reports. Only UnaryFinishMode makes a not-modified error a 304 response.
type FinishMode struct {
	// AllowEOF makes connect's end-of-stream signal a non-error.
	AllowEOF bool
	// Wire reports a handler's error or panic with the code that the server transports send for
	// it.
	Wire bool
	// HTTP adds to Wire the rule of connect's HTTP server transports: they send an uncoded error that
	// wraps os.ErrDeadlineExceeded, such as a network timeout, as CodeDeadlineExceeded.
	HTTP bool
	// allowNotModified makes a not-modified error a 304 response rather than an error.
	allowNotModified bool
	// liveCall is set by SpanFinish.modeFor for an error that a client call returned while its
	// CallContext wasn't done.
	liveCall bool
	// handlerEnd is set by SpanFinish.modeFor to the end of its HandlerContext, if it has ended.
	handlerEnd error
}

// UnaryFinishMode returns the finish mode of a unary call span over protocol whose request used
// httpMethod, which is empty if no HTTP request carried the call: only a Connect GET may be
// answered with a 304. wire is set on servers, which with an httpMethod also apply the rule of
// connect's HTTP server transports (see FinishMode.HTTP).
func UnaryFinishMode(protocol *Protocol, httpMethod string, wire bool) FinishMode {
	return FinishMode{
		allowNotModified: protocol.notModifiedEligible && httpMethod == http.MethodGet,
		Wire:             wire,
		HTTP:             wire && httpMethod != "",
	}
}

func (m FinishMode) codeOf(lib *Library, err error) Code {
	if m.Wire {
		return lib.wireCodeOf(err, m.HTTP, m.handlerEnd)
	}
	return lib.codeOf(err)
}

// panicCode is codeOf for a panic with err. On servers it is CodeInternal, the code of a call that
// its handler's panic fails: connectinprocess recovers the panic with that code, and HTTP/2 resets
// the stream with INTERNAL_ERROR.
func (m FinishMode) panicCode(lib *Library, err error) Code {
	if m.Wire {
		return CodeInternal
	}
	return lib.codeOf(err)
}

// SpanFinish describes how a span is classified when it finishes.
type SpanFinish struct {
	// Procedure is passed to the error check.
	Procedure string
	// Protocol selects the status and error detail tags. Nil is the unknown protocol, as
	// ProtocolFor("") returns it.
	Protocol *Protocol
	// Mode selects the non-error outcomes and the reported code.
	Mode FinishMode
	// CallContext, if set, is the context of the client call that the span is part of. A
	// *connect.Error with CodeCanceled whose tree holds no peer's verdict (see ErrorInfo.ClientSide
	// and Library.HoldsVerdict), that the call returns while CallContext isn't done is then not the
	// call's cancellation, so the non-error codes don't suppress it, unless it wraps context.Canceled,
	// as when an interceptor inside the tracing one cancels the context that it passes on: connect v1
	// and connecthttp report a peer's RST_STREAM(CANCEL) with that code, and so do connect v1 since
	// v1.21.1, and connect v2.0.2 and earlier, for a connection reset, a broken pipe or a closed
	// HTTP/2 stream. A ClientCall initialized with it also records an end of the stream's context that
	// an operation saw before the context watcher could run.
	CallContext context.Context
	// HandlerContext, if set, is the context of the handler whose call span finishes. With
	// FinishMode.HTTP, a remote *connect.Error that the handler returns once it has ended is then
	// reported with the code of its end, as connecthttp sends it in connect v2.1.0 and later.
	HandlerContext context.Context
}

// modeFor returns the finish mode of err, which the call returns now: its CallContext may be done
// by the time a client stream classifies its terminal error.
func (f *SpanFinish) modeFor(err error) FinishMode {
	mode := f.Mode
	mode.liveCall = err != nil && f.CallContext != nil && f.CallContext.Err() == nil
	if err != nil && f.HandlerContext != nil {
		mode.handlerEnd = f.HandlerContext.Err()
	}
	return mode
}

type finishOutcome struct {
	code        Code
	expectedEOF bool
	notModified bool
	recorded    error // the error to record on the span, if any
}

// classify sets *out to the outcome of a normalized, non-panic err. If the other rules record err,
// it then calls the error check, with *out recording err: a runtime.Goexit in the check, as
// t.FailNow does, gives no verdict, so a span that finishes with *out then records err as it
// would without a check.
func (c *Config) classify(out *finishOutcome, err error, procedure string, mode FinishMode) {
	if err == nil {
		*out = finishOutcome{}
		return
	}
	*out = finishOutcome{
		code:        mode.codeOf(c.lib, err),
		expectedEOF: mode.AllowEOF && c.lib.isExpectedStreamEOF(err),
		notModified: mode.allowNotModified && c.lib.isNotModified(err),
	}
	if out.expectedEOF || out.notModified || c.lib.isUncodedCancellation(err) || c.isNonErrorCode(err, out.code, mode) {
		return
	}
	out.recorded = err
	if c.errCheck != nil && !c.errCheck(procedure, err) {
		out.recorded = nil
	}
}

// isSuppressedTerminalError applies only the code-based rules of a call span finished with mode to
// a normalized err, never the error check, so client streams can compare terminal error candidates
// without calling it.
func (c *Config) isSuppressedTerminalError(err error, mode FinishMode) bool {
	return err == nil || (mode.allowNotModified && c.lib.isNotModified(err)) ||
		c.lib.isUncodedCancellation(err) || c.isNonErrorCode(err, mode.codeOf(c.lib, err), mode)
}

// isNonErrorCode reports whether code, err's code under mode, is one of the non-error codes, which
// a local CodeCanceled of a live client call that no cancellation caused is not (see
// SpanFinish.CallContext).
func (c *Config) isNonErrorCode(err error, code Code, mode FinishMode) bool {
	if !c.nonErrorCodes[code] {
		return false
	}
	if code != CodeCanceled || !mode.liveCall {
		return true
	}
	info := c.lib.inspect(err)
	return !info.Coded || info.isVerdict() || errors.Is(err, context.Canceled) || c.lib.holdsVerdict(err)
}

// IsExpectedStreamEOF reports whether err is connect's normal end-of-stream signal. err must be
// safe to inspect, as the errors that FinishOnReturn passes to its after function are.
func (c *Config) IsExpectedStreamEOF(err error) bool {
	return c.lib.isExpectedStreamEOF(err)
}

// FinishSpan finishes span, unless it is nil, with err as f classifies it. A panic in the error
// check finishes the span with the panic, which is then re-raised. A runtime.Goexit in the error
// check finishes the span as if there were no check.
func (c *Config) FinishSpan(span *tracer.Span, err error, f SpanFinish) {
	if span == nil {
		return
	}
	err = c.lib.normalizeError(err)
	var out finishOutcome
	var recorded error
	if panicked, value := recoverPanic(
		func() {
			c.classify(&out, err, f.Procedure, f.modeFor(err))
			recorded = c.tagOutcome(span, err, out, f.Protocol)
		},
		func(value any) { c.finishPanic(span, c.lib.panicError(value), f) },
		func() { c.endSpan(span, c.tagOutcome(span, err, out, f.Protocol)) },
	); panicked {
		panic(value)
	}
	// Outside of recoverPanic, whose frames would be in the stack that the span records.
	c.endSpan(span, recorded)
}

// finishPanic finishes span, unless it is nil, with err, the error of a panic. Unlike FinishSpan,
// it neither calls the error check nor applies the non-error rules: the panic is always recorded,
// even when its value would otherwise be suppressed, because it is re-raised and must stay visible
// in the trace.
func (c *Config) finishPanic(span *tracer.Span, err error, f SpanFinish) {
	if span == nil {
		return
	}
	err = c.lib.normalizeError(err)
	out := finishOutcome{code: f.Mode.panicCode(c.lib, err), recorded: err}
	c.endSpan(span, c.tagOutcome(span, err, out, f.Protocol))
}

// tagOutcome sets the tags that out gives a non-nil span, and returns the error that the span
// records, if any. Status tags reflect err even when out suppresses it.
func (c *Config) tagOutcome(span *tracer.Span, err error, out finishOutcome, protocol *Protocol) error {
	if protocol == nil {
		protocol = &unknownProtocol
	}
	failed := err != nil && !out.expectedEOF
	switch {
	case protocol.grpcStatus:
		var code uint32
		if failed {
			code = uint32(out.code)
		}
		span.SetTag(protocol.statusCodeTag, code)
	case failed && !out.notModified && protocol.statusCodeTag != "":
		span.SetTag(protocol.statusCodeTag, out.code.String())
	}
	if out.notModified {
		span.SetTag(ext.HTTPCode, notModifiedStatus)
	}
	if out.recorded == nil {
		return nil
	}
	if c.withErrorDetailTags {
		c.setErrorDetailTags(span, out.recorded, protocol)
	}
	return out.recorded
}

// endSpan finishes span, recording err unless it is nil.
func (c *Config) endSpan(span *tracer.Span, err error) {
	switch {
	case err == nil:
		span.Finish()
	case c.noDebugStack:
		span.Finish(tracer.WithError(err), tracer.NoDebugStack())
	default:
		span.Finish(tracer.WithError(err))
	}
}

// setErrorDetailTags tags span with the details of the *connect.Error in err's chain, by their
// index.
func (c *Config) setErrorDetailTags(span *tracer.Span, err error, protocol *Protocol) {
	if c.lib.ErrorDetails == nil {
		return
	}
	c.lib.ErrorDetails(err, ErrorDetailTags{span: span, protocol: protocol})
}

// ErrorDetailTags tags the span that records an error with the error's details. It is a value
// rather than a function so that passing it to Library.ErrorDetails costs no allocation.
type ErrorDetailTags struct {
	span     *tracer.Span
	protocol *Protocol
}

// set tags the span with detail, the error's detail at index.
func (t ErrorDetailTags) set(index int, detail proto.Message) {
	t.span.SetTag(t.protocol.statusDetailsPrefix+"_"+strconv.Itoa(index), protoimpl.X.MessageStringOf(detail))
}

// TagErrorDetails tags the span of tags with each detail in details that decode can decode, under
// its index in details. It skips a nil detail, keeping the indexes of the others: connect v1 keeps
// one where AddDetail is given nil or a Connect error body holds null.
func TagErrorDetails[D any](tags ErrorDetailTags, details []*D, decode func(*D) (proto.Message, error)) {
	for i, detail := range details {
		if detail == nil {
			continue
		}
		if message, err := decode(detail); err == nil {
			tags.set(i, message)
		}
	}
}

// FinishOnReturn finishes *span with *err as *f classifies it, then runs after, if set, with the
// normalized error. It must be deferred by a function that runs its traced code with guard.Run, and
// reads through pointers because the traced code may start the span and set *f: connect v1's unary
// client only knows the HTTP method that selects its finish mode once the request has been sent.
// A panic of the traced code, including a panic(nil) with GODEBUG=panicnil=1, still finishes the
// span and runs after while the panic is in flight. So does a panic in the error check, which is
// then re-raised. If the traced code calls runtime.Goexit, the span finishes as on a return. If the
// error check calls it, the span finishes as if there were no check, and after runs as on a
// return, before the Goexit continues.
func (c *Config) FinishOnReturn(guard *Guard, span **tracer.Span, err *error, f *SpanFinish, after func(err error, isPanic bool)) {
	if guard.panicked {
		panicErr := c.lib.panicError(guard.value)
		c.finishPanic(*span, panicErr, *f)
		if after != nil {
			after(panicErr, true)
		}
		return
	}
	opErr := c.lib.normalizeError(*err)
	if *span != nil {
		var out finishOutcome
		var recorded error
		if panicked, value := recoverPanic(
			func() {
				c.classify(&out, opErr, f.Procedure, f.modeFor(opErr))
				recorded = c.tagOutcome(*span, opErr, out, f.Protocol)
			},
			func(value any) { c.finishPanic(*span, c.lib.panicError(value), *f) },
			func() {
				c.endSpan(*span, c.tagOutcome(*span, opErr, out, f.Protocol))
				if after != nil {
					after(opErr, false)
				}
			},
		); panicked {
			if after != nil {
				after(c.lib.panicError(value), true)
			}
			panic(value)
		}
		// Outside of recoverPanic, whose frames would be in the stack that the span records.
		c.endSpan(*span, recorded)
	}
	if after != nil {
		after(opErr, false)
	}
}

// FinishOnOpenAbort finishes *span if the code that guard ran to open the stream of a call to
// procedure didn't return, since no stream will ever finish it: with the panic if it panicked, or
// without an error, as FinishOnReturn does, if it called runtime.Goexit, as t.FailNow does in an
// interceptor or fake transport. It must be deferred by the function that runs that code with
// guard.Run, which re-raises the panic. protocol is only called if that code didn't return, and
// returns the protocol to tag the status with.
func (c *Config) FinishOnOpenAbort(guard *Guard, span **tracer.Span, protocol func() *Protocol, procedure string) {
	if guard.returned {
		return
	}
	f := SpanFinish{Procedure: procedure, Protocol: protocol()}
	if guard.panicked {
		c.finishPanic(*span, c.lib.panicError(guard.value), f)
		return
	}
	c.FinishSpan(*span, nil, f)
}

// finishTerminal finishes a client stream's call span with its terminal error or, while the error
// check rejects the error chosen so far, with each of fallbacks in arrival order, each classified
// as f does with the mode of the operation that returned it. A panic, as the terminal error or from
// the error check, is always recorded; one from the error check is returned for the caller to
// re-raise, so that the runtime reports it as a new panic rather than as a recovered and re-raised
// one. A runtime.Goexit in the error check finishes the span with the error that it checked, as if
// there were no check.
func (c *Config) finishTerminal(span *tracer.Span, terminal terminalCandidate, fallbacks []terminalCandidate, f SpanFinish) (panicked bool, value any) {
	if terminal.isPanic {
		c.finishPanic(span, terminal.err, f)
		return false, nil
	}
	var chosen error
	var out finishOutcome
	var recorded error
	if panicked, value = recoverPanic(
		func() {
			c.classifyTerminal(&chosen, &out, terminal, fallbacks, f.Procedure)
			recorded = c.tagOutcome(span, chosen, out, f.Protocol)
		},
		func(value any) { c.finishPanic(span, c.lib.panicError(value), f) },
		func() { c.endSpan(span, c.tagOutcome(span, chosen, out, f.Protocol)) },
	); panicked {
		return true, value
	}
	// Outside of recoverPanic, whose frames would be in the stack that the span records.
	c.endSpan(span, recorded)
	return false, nil
}

// classifyTerminal sets *err and *out to terminal's error and outcome and, while the error check
// rejects the chosen error, to those of each fallback in arrival order that the check doesn't
// reject. While the check runs, they are those of the error that it checks, as classify sets them.
func (c *Config) classifyTerminal(err *error, out *finishOutcome, terminal terminalCandidate, fallbacks []terminalCandidate, procedure string) {
	*err = c.lib.normalizeError(terminal.err)
	c.classify(out, *err, procedure, terminal.mode)
	for _, fallback := range fallbacks {
		if out.recorded != nil {
			return
		}
		chosen, chosenOut := *err, *out
		*err = c.lib.normalizeError(fallback.err)
		if c.classify(out, *err, procedure, fallback.mode); out.recorded == nil {
			*err, *out = chosen, chosenOut
		}
	}
}
