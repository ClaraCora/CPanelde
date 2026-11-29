package platformclient

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ClaraCora/CPanelde/internal/agentv2"
	"github.com/gorilla/websocket"
)

func TestStreamUsesBearerHeaderAndDeliversEnvelope(t *testing.T) {
	authorized := make(chan bool, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorized <- r.Header.Get("Authorization") == "Bearer secret"
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteJSON(Event{ID: "evt_1", Type: "node.spec.replace", Revision: 4, Data: json.RawMessage(`{"node_id":12}`)})
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()

	events := make(chan Event, 1)
	statuses := make(chan bool, 2)
	stream := NewStream("ws"+strings.TrimPrefix(server.URL, "http"), "secret", 10*time.Millisecond, 20*time.Millisecond,
		func(event Event) { events <- event }, func(connected bool) { statuses <- connected })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go stream.Run(ctx)

	select {
	case ok := <-authorized:
		if !ok {
			t.Fatal("stream did not use bearer authentication")
		}
	case <-time.After(time.Second):
		t.Fatal("stream did not connect")
	}
	select {
	case event := <-events:
		if event.NodeID() != 12 || event.Revision != 4 {
			t.Fatalf("unexpected event: %+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("stream event not delivered")
	}
	if !stream.IsConnected() {
		t.Fatal("stream should be connected")
	}
	cancel()
}

func TestStreamBacksOffBeforeFirstConnection(t *testing.T) {
	attempts := make(chan time.Time, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts <- time.Now()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	const initial = 20 * time.Millisecond
	stream := NewStream("ws"+strings.TrimPrefix(server.URL, "http"), "", initial, 4*initial, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go stream.Run(ctx)
	var previous time.Time
	for _, minimum := range []time.Duration{0, initial, 2 * initial, 4 * initial} {
		select {
		case attempt := <-attempts:
			if attempt.Sub(previous) < minimum {
				t.Fatalf("reconnect delay = %v, want at least %v", attempt.Sub(previous), minimum)
			}
			previous = attempt
		case <-ctx.Done():
			t.Fatal("timed out waiting for reconnect")
		}
	}
}

func TestV2StreamRetriesWhenPeerStallsDuringAuthentication(t *testing.T) {
	attempts := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err = conn.ReadMessage(); err == nil {
			select {
			case attempts <- struct{}{}:
			default:
			}
			_, _, _ = conn.ReadMessage()
		}
	}))
	defer server.Close()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := loadV2Credentials("mch_test", rand.Text()+rand.Text(), base64.RawURLEncoding.EncodeToString(pub), filepath.Join(t.TempDir(), "identity.json"))
	if err != nil {
		t.Fatal(err)
	}
	stream := NewStream("ws"+strings.TrimPrefix(server.URL, "http"), "", time.Millisecond, time.Millisecond, nil, nil)
	if err := stream.EnableV2(creds, 75*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); stream.Run(ctx) }()
	defer func() { cancel(); <-done }()
	deadline := time.After(3 * time.Second)
	for range 2 {
		select {
		case <-attempts:
		case <-deadline:
			t.Fatal("stream did not retry the stalled handshake")
		}
	}
	if stream.IsConnected() {
		t.Fatal("unauthenticated stream reported connected")
	}
}

func TestV2StreamRemainsConnectedAfterAuthenticationDeadline(t *testing.T) {
	pub, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := loadV2Credentials("mch_test", rand.Text()+rand.Text(), base64.RawURLEncoding.EncodeToString(pub), filepath.Join(t.TempDir(), "identity.json"))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var request agentv2.HandshakeRequest
		if err := conn.ReadJSON(&request); err != nil {
			return
		}
		response, err := signedHandshakeResponse(request, private)
		if err != nil {
			t.Error(err)
			return
		}
		body, err := agentv2.EncodeHandshake(response)
		if err != nil {
			t.Error(err)
			return
		}
		if err := conn.WriteMessage(websocket.BinaryMessage, body); err != nil {
			return
		}
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()
	const timeout = 250 * time.Millisecond
	statuses := make(chan bool, 2)
	stream := NewStream("ws"+strings.TrimPrefix(server.URL, "http"), "", time.Second, time.Second, nil, func(online bool) { statuses <- online })
	if err := stream.EnableV2(creds, timeout); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); stream.runOnce(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-statuses:
	case <-done:
		t.Fatal("stream stopped before completing authentication")
	case <-time.After(3 * time.Second):
		t.Fatal("authentication did not finish")
	}
	select {
	case <-done:
		t.Fatal("authenticated idle stream closed at the handshake deadline")
	case <-time.After(2 * timeout):
	}
}
