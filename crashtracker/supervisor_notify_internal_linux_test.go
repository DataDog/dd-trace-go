// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package crashtracker

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestStripNotifyMainPID(t *testing.T) {
	for _, tt := range []struct {
		name      string
		input     string
		want      string
		mainPIDFD bool
	}{
		{name: "last line without newline", input: "READY=1\nMAINPID=123", want: "READY=1\n"},
		{name: "CRLF", input: "READY=1\r\nMAINPID=123\r\nMAINPIDFD=1\r\nSTATUS=ready\r\n", want: "READY=1\r\nSTATUS=ready\r\n", mainPIDFD: true},
		{name: "different key", input: "XMAINPID=123\n", want: "XMAINPID=123\n"},
		{name: "pidfd without newline", input: "READY=1\nMAINPIDFD=1", want: "READY=1\n", mainPIDFD: true},
		{name: "pidfd NUL terminated", input: "READY=1\nMAINPIDFD=1\x00", want: "READY=1\n", mainPIDFD: true},
		{name: "only main PID", input: "MAINPID=123"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, mainPIDFD := stripNotifyMainPID([]byte(tt.input))
			if string(got) != tt.want || mainPIDFD != tt.mainPIDFD {
				t.Errorf("stripNotifyMainPID(%q) = (%q, %t), want (%q, %t)", tt.input, got, mainPIDFD, tt.want, tt.mainPIDFD)
			}
		})
	}
}

func TestParseProcStatPPID(t *testing.T) {
	for _, tt := range []struct {
		name   string
		input  string
		want   int
		wantOK bool
	}{
		{name: "standard", input: "1234 (my-app) S 999 1234 1234 0 -1\n", want: 999, wantOK: true},
		{name: "comm with parens and spaces", input: "42 (a (b) c) R 77 42\n", want: 77, wantOK: true},
		{name: "malformed", input: "42 no-parens", want: 0, wantOK: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseProcStatPPID([]byte(tt.input))
			if got != tt.want || ok != tt.wantOK {
				t.Errorf("parseProcStatPPID(%q) = (%d, %t), want (%d, %t)", tt.input, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestSupervisorNotifyRelayPassesThroughNonUnixAddress(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "vsock:2:1234")
	var cmd exec.Cmd
	start, stop, err := supervisorNotifyRelay(&cmd)
	if stop != nil {
		t.Cleanup(stop)
	}
	if err != nil {
		t.Fatalf("supervisorNotifyRelay error = %v, want nil", err)
	}
	if len(cmd.Env) != 0 {
		t.Errorf("supervisorNotifyRelay changed the child environment: %v", cmd.Env)
	}
	start(os.Getpid())
	stop()
}

func TestSupervisorNotifyRelayAcceptsApplicationPID(t *testing.T) {
	manager, send := newNotifyRelayTestSockets(t, os.Getpid())
	const message = "READY=1"
	send(message, nil)
	if err := manager.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var payload [32]byte
	n, err := manager.Read(payload[:])
	if err != nil || string(payload[:n]) != message {
		t.Fatalf("read application notification = %q, %v, want %q", payload[:n], err, message)
	}
}

func TestSupervisorNotifyRelayAcceptsDescendantPID(t *testing.T) {
	// The test process is a direct child of os.Getppid(), so setting appPID to
	// our parent exercises the /proc/<pid>/stat descendant walk.
	manager, send := newNotifyRelayTestSockets(t, os.Getppid())
	const message = "READY=1"
	send(message, nil)
	if err := manager.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var payload [32]byte
	n, err := manager.Read(payload[:])
	if err != nil || string(payload[:n]) != message {
		t.Fatalf("read descendant notification = %q, %v, want %q", payload[:n], err, message)
	}
}

func TestSupervisorNotifyRelayRejectsOtherPID(t *testing.T) {
	manager, send := newNotifyRelayTestSockets(t, os.Getpid()+1)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	send("READY=1", unix.UnixRights(int(w.Fd())))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var probe [1]byte
	if _, err := r.Read(probe[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("read rejected descriptor pipe: %v, want EOF", err)
	}
	if err := manager.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Read(probe[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read rejected notification: %v, want a timeout", err)
	}
}

func TestSupervisorNotifyRelayDropsTruncatedDatagram(t *testing.T) {
	manager, send := newNotifyRelayTestSockets(t, os.Getpid())
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	send(strings.Repeat("A", notifyPayloadSize+1), unix.UnixRights(int(w.Fd())))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var probe [1]byte
	if _, err := r.Read(probe[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("read dropped descriptor pipe: %v, want EOF", err)
	}
	if err := manager.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Read(probe[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read truncated notification: %v, want a timeout", err)
	}
}

func TestSupervisorNotifyRelayFDEdgeCases(t *testing.T) {
	t.Run("standalone_mainpidfd_drops_message_and_closes_fd", func(t *testing.T) {
		manager, send := newNotifyRelayTestSockets(t, os.Getpid())
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()
		send("MAINPIDFD=1\n", unix.UnixRights(int(w.Fd())))
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if err := r.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		var probe [1]byte
		if _, err := r.Read(probe[:]); !errors.Is(err, io.EOF) {
			t.Fatalf("read standalone MAINPIDFD pipe: %v, want EOF", err)
		}
		if err := manager.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		if _, err := manager.Read(probe[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("read standalone MAINPIDFD notification: %v, want timeout", err)
		}
	})

	t.Run("multi_fd_fdstore_forwards_all_fds", func(t *testing.T) {
		manager, send := newNotifyRelayTestSockets(t, os.Getpid())
		r1, w1, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r1.Close()
		defer w1.Close()
		r2, w2, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r2.Close()
		defer w2.Close()
		_, _ = w1.WriteString("one")
		_, _ = w2.WriteString("two")

		send("FDSTORE=1\n", unix.UnixRights(int(r1.Fd()), int(r2.Fd())))
		if err := manager.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		var buf [64]byte
		oob := make([]byte, unix.CmsgSpace(2*4))
		n, oobn, _, _, err := manager.ReadMsgUnix(buf[:], oob)
		if err != nil {
			t.Fatal(err)
		}
		if string(buf[:n]) != "FDSTORE=1\n" {
			t.Fatalf("payload = %q, want %q", buf[:n], "FDSTORE=1\n")
		}
		cmsgs, err := unix.ParseSocketControlMessage(oob[:oobn])
		if err != nil {
			t.Fatal(err)
		}
		var gotFDs []int
		for _, m := range cmsgs {
			fds, err := unix.ParseUnixRights(&m)
			if err != nil {
				t.Fatal(err)
			}
			gotFDs = append(gotFDs, fds...)
		}
		if len(gotFDs) != 2 {
			t.Fatalf("forwarded %d FDs, want 2", len(gotFDs))
		}
		for i, want := range []string{"one", "two"} {
			f := os.NewFile(uintptr(gotFDs[i]), "forwarded")
			var data [3]byte
			_, err := io.ReadFull(f, data[:])
			_ = f.Close()
			if err != nil || string(data[:]) != want {
				t.Fatalf("FD %d read = (%q, %v), want (%q, nil)", i, data[:], err, want)
			}
		}
	})

	t.Run("drain_forwards_queued_packet_after_deadline", func(t *testing.T) {
		managerAddr := &net.UnixAddr{Name: filepath.Join(t.TempDir(), "notify"), Net: "unixgram"}
		manager, err := net.ListenUnixgram("unixgram", managerAddr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = manager.Close() })

		relayName := fmt.Sprintf("@dd-ct-notify-drain-%d-%d", os.Getpid(), time.Now().UnixNano())
		relayConn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: relayName, Net: "unixgram"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = relayConn.Close() })
		raw, err := relayConn.SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		var sockErr error
		if err := raw.Control(func(fd uintptr) {
			sockErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PASSCRED, 1)
		}); err != nil || sockErr != nil {
			t.Fatalf("enable SO_PASSCRED: %v / %v", err, sockErr)
		}

		// Queue a packet before calling relayNotifications with an already-expired
		// read deadline so loop 1 exits immediately and loop 2 drains the packet.
		sender, err := unix.Socket(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(sender) })
		if _, err := unix.SendmsgN(sender, []byte("STOPPING=1\n"), nil, &unix.SockaddrUnix{Name: relayName}, 0); err != nil {
			t.Fatal(err)
		}
		if err := relayConn.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
		relayNotifications(relayConn, raw, managerAddr, os.Getpid())

		if err := manager.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		var payload [32]byte
		n, err := manager.Read(payload[:])
		if err != nil || string(payload[:n]) != "STOPPING=1\n" {
			t.Fatalf("drained notification = (%q, %v), want (%q, nil)", payload[:n], err, "STOPPING=1\n")
		}
	})
}

func newNotifyRelayTestSockets(t *testing.T, appPID int) (*net.UnixConn, func(string, []byte)) {
	t.Helper()
	managerAddr := &net.UnixAddr{Name: filepath.Join(t.TempDir(), "notify"), Net: "unixgram"}
	manager, err := net.ListenUnixgram("unixgram", managerAddr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	t.Setenv("NOTIFY_SOCKET", managerAddr.Name)
	missing := filepath.Join(t.TempDir(), "missing")
	t.Setenv("TMPDIR", missing)

	var cmd exec.Cmd
	start, stop, err := supervisorNotifyRelay(&cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	if len(cmd.Env) != 1 || !strings.HasPrefix(cmd.Env[0], "NOTIFY_SOCKET=@") {
		t.Fatalf("child environment = %q, want an abstract NOTIFY_SOCKET", cmd.Env)
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat TMPDIR: %v, want a missing directory", err)
	}
	start(appPID)
	addr := &unix.SockaddrUnix{Name: strings.TrimPrefix(cmd.Env[0], "NOTIFY_SOCKET=")}
	sender, err := unix.Socket(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(sender) })
	return manager, func(message string, control []byte) {
		t.Helper()
		if _, err := unix.SendmsgN(sender, []byte(message), control, addr, 0); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSupervisorNotifyRelayStopBeforeStart(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "@unused")
	var cmd exec.Cmd
	_, stop, err := supervisorNotifyRelay(&cmd)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stop blocked before start")
	}
}
