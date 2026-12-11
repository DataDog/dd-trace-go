// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package crashtracker

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/DataDog/dd-trace-go/v2/internal/env"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
)

const (
	notifyWriteDeadline      = time.Second
	notifyPayloadSize        = 64 * 1024
	scmMaxFD                 = 253
	notifyMaxDescendantDepth = 64
)

func supervisorNotifyRelay(cmd *exec.Cmd) (start func(appPID int), stop func(), err error) {
	const notifySocket = "NOTIFY_SOCKET"
	address := env.Get(notifySocket)
	if address == "" {
		return func(int) {}, func() {}, nil
	}
	if address[0] != '/' && address[0] != '@' {
		// The relay cannot serve non-Unix sockets: AF_VSOCK carries no
		// SCM_CREDENTIALS. Pass the socket through unsupervised, as before.
		return func(int) {}, func() {}, nil
	}
	var suffix [8]byte
	rand.Read(suffix[:])
	name := fmt.Sprintf("@dd-ct-notify-%d-%x", os.Getpid(), suffix)
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: name, Net: "unixgram"})
	if err != nil {
		return nil, nil, err
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	var socketErr error
	if err := raw.Control(func(fd uintptr) {
		socketErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PASSCRED, 1)
	}); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	if socketErr != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("enable SO_PASSCRED: %w", socketErr)
	}
	cmd.Env = append(cmd.Env, notifySocket+"="+name)
	manager := &net.UnixAddr{Name: address, Net: "unixgram"}
	var done chan struct{}
	start = func(appPID int) {
		if done != nil {
			return
		}
		done = make(chan struct{})
		go func() {
			defer close(done)
			relayNotifications(conn, raw, manager, appPID)
		}()
	}
	stop = func() {
		if done != nil {
			// Stop new packets, then drain packets that the child sent before exit.
			_ = raw.Control(func(fd uintptr) { _ = unix.Shutdown(int(fd), unix.SHUT_RD) })
			_ = conn.SetWriteDeadline(time.Now().Add(notifyWriteDeadline))
			_ = conn.SetReadDeadline(time.Now())
			<-done
		}
		_ = conn.Close()
	}
	return start, stop, nil
}

func relayNotifications(conn *net.UnixConn, raw syscall.RawConn, manager *net.UnixAddr, appPID int) {
	// Linux permits at most scmMaxFD (253) descriptors in one datagram (SCM_MAX_FD).
	control := make([]byte, unix.CmsgSpace(unix.SizeofUcred)+unix.CmsgSpace(scmMaxFD*4))
	// Fixed-size buffers: forward drops truncated datagrams (MSG_TRUNC or
	// MSG_CTRUNC) and senders that fail the credential check.
	payload := make([]byte, notifyPayloadSize)
	var n, oobn, flags int
	var readErr error
	receive := func(fd uintptr) {
		n, oobn, flags, _, readErr = unix.Recvmsg(int(fd), payload, control, unix.MSG_CMSG_CLOEXEC)
	}
	forward := func() {
		var fds []int
		defer func() {
			for _, fd := range fds {
				_ = unix.Close(fd)
			}
		}()
		var cred *unix.Ucred
		for remaining := control[:oobn]; len(remaining) >= unix.CmsgLen(0); {
			header, data, rest, err := unix.ParseOneSocketControlMessage(remaining)
			if err != nil {
				return
			}
			remaining = rest
			if header.Level != unix.SOL_SOCKET {
				continue
			}
			msg := &unix.SocketControlMessage{Header: header, Data: data}
			switch header.Type {
			case unix.SCM_RIGHTS:
				rights, _ := unix.ParseUnixRights(msg)
				fds = append(fds, rights...)
			case unix.SCM_CREDENTIALS:
				cred, _ = unix.ParseUnixCredentials(msg)
			}
		}
		if flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 || cred == nil {
			log.Debug("crashtracker: notify relay dropped a truncated or uncredentialed datagram")
			return
		}
		if !isNotifySenderAllowed(int(cred.Pid), appPID) {
			log.Debug("crashtracker: notify relay dropped a datagram from PID %d", cred.Pid)
			return
		}
		data, mainPIDFD := stripNotifyMainPID(payload[:n])
		if len(data) != 0 {
			var rights []byte
			// systemd accepts a pidfd handoff only with exactly one descriptor.
			if len(fds) != 0 && !(mainPIDFD && len(fds) == 1) {
				rights = unix.UnixRights(fds...)
			}
			if _, _, err := conn.WriteMsgUnix(data, rights, manager); err != nil {
				log.Warn("crashtracker: notify relay forward failed: %v", err.Error()) //errtrack:ignore notify socket send failure
			}
		}
	}
	for {
		if err := raw.Read(func(fd uintptr) bool {
			receive(fd)
			return !errors.Is(readErr, unix.EAGAIN)
		}); err != nil {
			if !errors.Is(err, os.ErrDeadlineExceeded) && !errors.Is(err, net.ErrClosed) {
				log.Warn("crashtracker: notify relay stopped: %v", err.Error()) //errtrack:ignore notify socket read failure
			}
			break
		}
		if errors.Is(readErr, unix.EINTR) {
			continue
		}
		if readErr != nil {
			log.Warn("crashtracker: notify relay stopped: %v", readErr.Error()) //errtrack:ignore notify socket receive failure
			return
		}
		forward()
	}
	// raw.Control runs receive directly on the non-blocking fd, without the
	// netpoller or the read deadline. The drain ends when the queue empties
	// and Recvmsg returns EAGAIN.
	for {
		if err := raw.Control(receive); err != nil {
			if !errors.Is(err, net.ErrClosed) {
				log.Warn("crashtracker: notify relay drain stopped: %v", err.Error()) //errtrack:ignore notify socket drain failure
			}
			return
		}
		if errors.Is(readErr, unix.EINTR) {
			continue
		}
		if readErr != nil {
			if !errors.Is(readErr, unix.EAGAIN) && !errors.Is(readErr, unix.EWOULDBLOCK) {
				log.Warn("crashtracker: notify relay drain stopped: %v", readErr.Error()) //errtrack:ignore notify socket drain failure
			}
			return
		}
		forward()
	}
}

func isNotifySenderAllowed(senderPID, appPID int) bool {
	if senderPID <= 0 || appPID <= 0 {
		return false
	}
	if senderPID == appPID {
		return true
	}
	pid := senderPID
	for range notifyMaxDescendantDepth {
		ppid, ok := procParentPID(pid)
		if !ok || ppid <= 0 || ppid == pid {
			return false
		}
		if ppid == appPID {
			return true
		}
		if ppid == 1 {
			return false
		}
		pid = ppid
	}
	return false
}

func procParentPID(pid int) (int, bool) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, false
	}
	return parseProcStatPPID(data)
}

func parseProcStatPPID(data []byte) (int, bool) {
	// The comm field is enclosed in parentheses and can contain spaces or ')'.
	endComm := bytes.LastIndexByte(data, ')')
	if endComm < 0 || endComm+2 >= len(data) {
		return 0, false
	}
	fields := strings.Fields(string(data[endComm+2:]))
	if len(fields) < 2 {
		return 0, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, false
	}
	return ppid, true
}

func stripNotifyMainPID(data []byte) ([]byte, bool) {
	out := data[:0]
	var mainPIDFD bool
	for len(data) != 0 {
		end := bytes.IndexAny(data, "\r\n") + 1
		if end == 0 {
			end = len(data)
		} else if end < len(data) && data[end-1] == '\r' && data[end] == '\n' {
			end++
		}
		line := data[:end]
		switch {
		case bytes.HasPrefix(line, []byte("MAINPID=")):
		case bytes.Equal(bytes.TrimRight(line, "\r\n"), []byte("MAINPIDFD=1")),
			end == len(data) && bytes.Equal(line, []byte("MAINPIDFD=1\x00")):
			mainPIDFD = true
		default:
			out = append(out, line...)
		}
		data = data[end:]
	}
	return out, mainPIDFD
}
