// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package openfeature

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	rc "github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/remoteconfig"
)

// agentPoll is what the tests read from a Remote Config poll request.
type agentPoll struct {
	clientID     string
	capabilities *big.Int
	products     []string
}

func readAgentPoll(r *http.Request) agentPoll {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Client struct {
			ID           string   `json:"id"`
			Products     []string `json:"products"`
			Capabilities []byte   `json:"capabilities"`
		} `json:"client"`
	}
	_ = json.Unmarshal(body, &req)
	return agentPoll{req.Client.ID, new(big.Int).SetBytes(req.Client.Capabilities), req.Client.Products}
}

func (p agentPoll) reportsEvaluation() bool {
	return p.capabilities.Bit(int(remoteconfig.FFEFlagEvaluation)) == 1
}

// agentTargets builds an unsigned targets response holding the given files.
func agentTargets(version int, files map[string]string) []byte {
	targets := map[string]any{}
	targetFiles := make([]map[string]any, 0, len(files))
	paths := make([]string, 0, len(files))
	for path, raw := range files {
		sum := sha256.Sum256([]byte(raw))
		targets[path] = map[string]any{
			"custom": map[string]any{"v": version},
			"hashes": map[string]string{"sha256": hex.EncodeToString(sum[:])},
			"length": len(raw),
		}
		targetFiles = append(targetFiles, map[string]any{"path": path, "raw": []byte(raw)})
		paths = append(paths, path)
	}
	slices.Sort(paths)
	signed, _ := json.Marshal(map[string]any{"signed": map[string]any{
		"_type":        "targets",
		"custom":       map[string]any{"opaque_backend_state": "test"},
		"expires":      "2099-01-01T00:00:00Z",
		"spec_version": "1.0.0",
		"targets":      targets,
		"version":      version,
	}})
	out, _ := json.Marshal(map[string]any{"targets": signed, "target_files": targetFiles, "client_configs": paths})
	return out
}

func testRCConfig(url string) remoteconfig.ClientConfig {
	cfg := remoteconfig.DefaultClientConfig()
	cfg.AgentURL = url
	cfg.PollInterval = 20 * time.Millisecond
	// Without a client timeout, Stop waits only its one-second floor for a
	// held poll.
	cfg.HTTP = &http.Client{}
	return cfg
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// updateLog records the updates a callback receives.
type updateLog struct {
	mu      sync.Mutex
	updates []remoteconfig.ProductUpdate
}

func (l *updateLog) callback(update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.updates = append(l.updates, cloneUpdate(update))
	return nil
}

func (l *updateLog) received(path, value string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.ContainsFunc(l.updates, func(u remoteconfig.ProductUpdate) bool {
		raw, ok := u[path]
		return ok && string(raw) == value
	})
}

func cloneUpdate(u remoteconfig.ProductUpdate) remoteconfig.ProductUpdate {
	c := make(remoteconfig.ProductUpdate, len(u))
	maps.Copy(c, u)
	return c
}

// The poll request, not only the client's registered set, must stop
// reporting the evaluation capability once the last provider detaches, and
// report it again when a provider attaches.
func TestEvaluationCapabilityFollowsAttachedProviders(t *testing.T) {
	ResetForTest()
	defer ResetForTest()
	defer remoteconfig.Reset()

	var mu sync.Mutex
	var polls []agentPoll
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		polls = append(polls, readAgentPoll(r))
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	// pollAfter waits for a poll made after the ones seen so far and returns it.
	pollAfter := func() agentPoll {
		mu.Lock()
		seen := len(polls)
		mu.Unlock()
		var last agentPoll
		eventually(t, "a new poll", func() bool {
			mu.Lock()
			defer mu.Unlock()
			// The poll in flight may have been built before the change.
			if len(polls) < seen+2 {
				return false
			}
			last = polls[len(polls)-1]
			return true
		})
		return last
	}

	require.NoError(t, remoteconfig.Start(testRCConfig(srv.URL)))
	require.NoError(t, SubscribeRC())
	eventually(t, "a poll for FFE_FLAGS", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.ContainsFunc(polls, func(p agentPoll) bool { return slices.Contains(p.products, FFEProductName) })
	})
	mu.Lock()
	first := polls[slices.IndexFunc(polls, func(p agentPoll) bool { return slices.Contains(p.products, FFEProductName) })]
	mu.Unlock()
	assert.True(t, first.reportsEvaluation(), "the first poll for FFE_FLAGS must report the evaluation capability")

	detach, ok := AttachCallback(func(remoteconfig.ProductUpdate) map[string]rc.ApplyStatus { return nil })
	require.True(t, ok)
	detach()
	assert.False(t, pollAfter().reportsEvaluation(), "a poll after the last provider detached still reports the evaluation capability")

	detach, ok = AttachCallback(func(remoteconfig.ProductUpdate) map[string]rc.ApplyStatus { return nil })
	require.True(t, ok)
	defer detach()
	assert.True(t, pollAfter().reportsEvaluation(), "a poll after a provider attached again must report the evaluation capability")
}

// After remoteconfig.Stop, a poll of the stopped client can finish after a
// new client subscribed. Its update must reach neither the attached
// providers nor the replay buffer of the new subscription.
func TestUpdateFromStoppedClientIsIgnored(t *testing.T) {
	ResetForTest()
	defer ResetForTest()
	defer remoteconfig.Reset()

	const pathA = "datadog/2/FFE_FLAGS/a/config"
	const pathB = "datadog/2/FFE_FLAGS/b/config"
	var mu sync.Mutex
	var firstClient string
	var holdFirst, servedFirst bool
	servedSecond := false
	held := make(chan struct{})
	release := make(chan struct{})
	answered := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		poll := readAgentPoll(r)
		mu.Lock()
		if firstClient == "" {
			firstClient = poll.clientID
		}
		switch {
		case poll.clientID == firstClient && holdFirst:
			holdFirst = false
			mu.Unlock()
			close(held)
			<-release
			_, _ = w.Write(agentTargets(3, map[string]string{pathA: "a-stale"}))
			close(answered)
			return
		case poll.clientID == firstClient && !servedFirst && slices.Contains(poll.products, FFEProductName):
			servedFirst = true
			mu.Unlock()
			_, _ = w.Write(agentTargets(2, map[string]string{pathA: "a-v1"}))
			return
		case poll.clientID != firstClient && !servedSecond && slices.Contains(poll.products, FFEProductName):
			servedSecond = true
			mu.Unlock()
			_, _ = w.Write(agentTargets(2, map[string]string{pathB: "b-v1"}))
			return
		}
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	// The first client delivers path a to an attached provider.
	var live updateLog
	require.NoError(t, remoteconfig.Start(testRCConfig(srv.URL)))
	require.NoError(t, SubscribeRC())
	detach, ok := AttachCallback(live.callback)
	require.True(t, ok)
	defer detach()
	eventually(t, "path a from the first client", func() bool { return live.received(pathA, "a-v1") })

	// Its next poll is held at the Agent while the client stops, and a new
	// client subscribes and delivers path b.
	mu.Lock()
	holdFirst = true
	mu.Unlock()
	<-held
	remoteconfig.Stop()
	require.NoError(t, remoteconfig.Start(testRCConfig(srv.URL)))
	require.NoError(t, SubscribeRC())
	eventually(t, "path b from the new client", func() bool { return live.received(pathB, "b-v1") })

	// The Agent now answers the stopped client's poll.
	close(release)
	<-answered
	time.Sleep(500 * time.Millisecond) // The stopped client applies the answer.

	assert.False(t, live.received(pathA, "a-stale"), "an attached provider received an update from the stopped client")
	var late updateLog
	detachLate, ok := AttachCallback(late.callback)
	require.True(t, ok)
	defer detachLate()
	require.Len(t, late.updates, 1)
	assert.Equal(t, remoteconfig.ProductUpdate{pathB: []byte("b-v1")}, late.updates[0],
		"a provider attached later must replay only what the new client delivered")
}
