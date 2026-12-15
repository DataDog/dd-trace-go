// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package crashtracker sends structured crash reports to Datadog Error Tracking.
//
// Start re-executes the application as a child with the same arguments,
// environment, and standard streams. The original process becomes a supervisor.
// It reads the child's crash dump through a pipe registered with
// [runtime/debug.SetCrashOutput]. It parses and uploads the report before it
// exits. With the default client, the upload phase has an overall deadline of
// 10 seconds, including retries, after a pipe-EOF wait of at most 2 seconds, so
// the exit takes about 12 seconds at most after a crash. During that time the
// supervisor ignores stop signals. A custom client from WithHTTPClient must
// honor request contexts for this bound. The default client limits each attempt
// to 3 seconds for Agent uploads and 5 seconds for agentless uploads.
// A custom client keeps its own per-attempt timeout. A normal exit does not
// produce a report.
//
// # Lifecycle
//
// Start must be the first statement in main:
//
//	func main() {
//	    if err := crashtracker.Start(); err != nil {
//	        log.Printf("crashtracker.Start: %v", err)
//	    }
//
//	    // Application code starts here.
//	}
//
// All package initialization and any code before Start run twice, once in the
// supervisor and once in the application. Keep externally visible work after
// Start. Crashes during package initialization or before Start are not captured.
// The supervisor does not return from Start. The child registers the inherited
// crash pipe, removes the crash pipe marker, and returns. Subprocesses that
// start after Start do not inherit the crash pipe or its marker. Code that runs
// before Start, such as package init, can inherit both. The marker names the
// supervisor's PID. The child takes the child role only if that PID is its
// parent PID. If startup fails, Start returns an error so the application can
// continue without crash tracking.
//
// If another component calls [runtime/debug.SetCrashOutput] after Start, it
// replaces the crash pipe. On Unix, if the crash pipe is empty, the supervisor
// warns when SIGSEGV, SIGBUS, SIGILL, SIGFPE, SIGTRAP, or SIGABRT kills the
// application. SIGQUIT is excluded because operators send it for thread dumps.
// The supervisor also warns if the application exits with code 2 and the stderr
// relay sees a panic, a fatal error, or one of those six signal headers. The
// relay runs in detached mode with non-terminal stderr. Windows does not emit
// this warning.
//
// With a manual Start as the first statement of main, a tracer or profiler that
// main starts later runs only in the application. A tracer or profiler that a
// package init function starts still runs in both processes.
//
// There is no Stop. Process exit closes the pipe. Do not defer an unregister
// call. Deferred functions run before the runtime writes a panic dump.
// Start is idempotent. Later calls return the result of the first call.
//
// # Process lifecycle and containers
//
// The application runs as a child, so its PID differs from the container main
// PID. In the application, os.Getppid() returns the supervisor's PID. The
// supervisor stays alive until the upload finishes or its deadline expires.
// This keeps container teardown from interrupting the upload after a crash.
//
// On Unix, terminal mode requires a controlling terminal, a supervisor PID other
// than 1, and a parent PID above 1. The child shares the supervisor's process group
// in terminal mode. Otherwise, detached mode gives the child its own process group.
// Detached mode gives the child the terminal foreground only if the supervisor
// owns it. If the supervisor does not own the terminal foreground, the child
// does not get it either, the same as the application without crash tracking,
// so a terminal read can stop it with SIGTTIN.
//
// Detached mode forwards external signals to the child's PID. Both modes exclude
// runtime signals (SIGCHLD, SIGURG, SIGPROF), SIGPIPE, SIGABRT, SIGTTIN,
// SIGTTOU, and synchronous fault signals.
// Terminal mode also excludes SIGINT, SIGQUIT, SIGHUP, SIGWINCH, SIGTSTP, and SIGCONT.
// It excludes SIGINFO on Darwin and BSDs. The terminal and shell deliver these
// terminal signals to the job group. If you send one only to the supervisor PID,
// the application does not receive it. Other forwarded signals sent to the whole
// job group, such as with kill %1, can reach the application twice.
//
// On Windows, console Ctrl events reach both processes. The supervisor catches
// os.Interrupt with a private handler and does not forward signals.
//
// On Unix, non-close-on-exec inherited descriptors keep their numbers. This
// requires /dev/fd. Without it, Start returns an error and the application
// continues without supervision. After the child starts, the supervisor closes
// its copies of those duplicated descriptors.
//
// On Unix, detached mode also relays the stderr of the application. The runtime
// writes the text of a fatal error, such as "concurrent map writes", to stderr
// only. The supervisor needs that text for the error message of the report. So
// descriptor 2 of the application is a pipe. The supervisor copies every byte,
// unchanged and in order, to the original stderr. It scans up to 4 KiB per
// line and keeps the last fatal error line (with a printable message up to
// 256 bytes) and the last stack limit line. If the
// original stderr breaks, the supervisor drops the bytes and the application
// keeps running. Terminal mode and a terminal on stderr do not use the relay.
// Then a fatal error report has a generic message.
//
// The relay has these effects on the application:
//   - Descriptor 2 is a pipe and not the original file or socket. A consumer
//     that compares it with JOURNAL_STREAM, such as a logger that writes to the
//     journal directly, falls back to plain stderr.
//   - On Unix systems other than Linux, no parent-death signal applies. If the
//     supervisor dies, the application receives SIGPIPE on its next stderr write.
//   - If stdout and stderr share one file, the order of their output is no
//     longer exact.
//   - After the application exits, the supervisor waits up to 100 ms when no
//     crash dump arrives, or up to two seconds when a crash dump arrives, for
//     the pipe to close. A descendant that outlives the application and inherits stderr
//     gets a broken pipe when the supervisor exits.
//
// For systemd socket activation, the child updates LISTEN_PID to its own PID if
// the value names the supervisor. It does the same for WATCHDOG_PID. It
// preserves LISTEN_FDS and LISTEN_FDNAMES.
//
// Under systemd, the supervisor stays the main process of the service.
// On Linux, if NOTIFY_SOCKET is set, the supervisor relays application
// notifications, including readiness, watchdog keep-alives, and file descriptors.
// The notify relay accepts notifications from the application process and
// its descendants. It forwards them as the main process, so NotifyAccess=main
// and NotifyAccess=exec also accept the descendants' notifications.
// The notify relay drops MAINPID= and MAINPIDFD=1 lines. It closes the pidfd
// sent with MAINPIDFD=1 when it is the message's only descriptor.
// A service can use NotifyAccess=main. If the supervisor cannot open the
// notify relay socket, Start returns an error and the application runs
// without crash tracking.
// With KillMode=control-group, the default, systemd sends the stop signal to
// both processes. The supervisor also forwards it, so the application can
// receive SIGTERM twice.
//
// On Linux, if the supervisor is PID 1, it reaps every exited child except
// the application. Code that runs before Start must not start subprocesses,
// because their Wait can fail with "no child processes".
// It keeps the application's exit status separate from these descendants.
//
// The supervisor propagates the child's exit code. On Unix,
// it re-raises SIGHUP, SIGINT, SIGTERM, or SIGKILL if that signal killed the child.
// For other signals, it exits with code 128 plus the signal number. It does not
// re-raise signals that could produce a second crash dump from the supervisor.
// On Linux, the kernel kills the child if the supervisor dies. On other
// platforms the child keeps running without crash reporting, except when the
// stderr relay is active: then the child receives SIGPIPE on its next stderr
// write, as noted above. On those platforms,
// if the supervisor dies before the child calls Start, the child sees a stray
// marker and supervises itself, so the application runs one generation deeper.
//
// # Cost
//
// Supervision adds one process and one fork/exec to every start. Short-lived
// command-line tools and serverless functions pay most, because the extra init
// and fork/exec are a large part of their run time. Init-heavy binaries also pay
// more, because the supervisor keeps its init heap for the lifetime of the
// application.
//
// The supervisor's memory limit is soft. Near the 256 MiB limit the runtime
// throttles through GC assist. The real peak adds the supervisor's init heap
// and the raw dump to the parse cost that the measure test bounds.
//
// # Configuration
//
// The supervisor resolves environment settings and Start options before it
// starts the child. It uses that configuration for the upload in the same
// process, including a custom client from WithHTTPClient. The child ignores
// Start options. DD_CRASHTRACKING_ENABLED=false disables supervision unless
// WithEnabled overrides it.
//
// # Orchestrion
//
// The Orchestrion integration injects Start as the first statement of main.
// It uses DD_* environment configuration. It is opt-in. The
// github.com/DataDog/dd-trace-go/orchestrion/all package does not include it.
// To enable it, import this package in orchestrion.tool.go:
//
//	import _ "github.com/DataDog/dd-trace-go/v2/crashtracker" // integration
//
// A later Start call with options is a no-op. Use environment configuration
// instead of programmatic options with this integration.
//
// With this integration, the supervisor does not start the tracer or the
// profiler. The application starts both. If supervision fails, Start returns
// an error, and the tracer and profiler start at the Start call site instead
// of in init.
//
// # otelc
//
// The otelc rules in otelc.yaml inject Start as the first statement of main,
// before the injected tracer start. They are opt-in. The
// github.com/DataDog/dd-trace-go/otelc/all package does not include them. To
// enable them, import this package in otel.instrumentation.go:
//
//	import _ "github.com/DataDog/dd-trace-go/v2/crashtracker" // integration
//
// With otelc, the tracer starts in main after Start, so the supervisor does
// not start it. A tracer or profiler that an init function of package main
// starts still runs in both processes.
//
// # Goroutine stack completeness
//
// Go uses GOTRACEBACK=single by default. Set GOTRACEBACK=all in the process
// environment to include all goroutines in the report's error.threads field.
package crashtracker
