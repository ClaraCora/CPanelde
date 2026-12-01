package xray

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ClaraCora/CPanelde/internal/config"
	"github.com/ClaraCora/CPanelde/internal/kernel"
	"github.com/ClaraCora/CPanelde/internal/model"
	"github.com/sagernet/sing-shadowsocks/shadowimpl"
	MData "github.com/sagernet/sing/common/metadata"
)

// Keep these client passwords independent of the Agent's credential builder.
// They represent the URI/Clash subscription values issued before the upgrade.
func TestShadowsocksSubscriptionTCPAccounting(t *testing.T) {
	const userUUID = "11111111-2222-4333-8444-555555555555"
	const server128 = "AAECAwQFBgcICQoLDA0ODw=="
	const server256 = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
	for _, tc := range []struct{ cipher, serverKey, password string }{
		{"aes-128-gcm", "", userUUID},
		{"aes-256-gcm", "", userUUID},
		{"chacha20-ietf-poly1305", "", userUUID},
		{"2022-blake3-aes-128-gcm", server128, server128 + ":MTExMTExMTEtMjIyMi00Mw=="},
		{"2022-blake3-aes-256-gcm", server256, server256 + ":MTExMTExMTEtMjIyMi00MzMzLTg0NDQtNTU1NTU1NTU="},
	} {
		t.Run(tc.cipher, func(t *testing.T) {
			backend, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer backend.Close()
			request := bytes.Repeat([]byte("r"), 751)
			reply := bytes.Repeat([]byte("s"), 1963)
			done := make(chan error, 1)
			go func() {
				c, err := backend.Accept()
				if err != nil {
					done <- err
					return
				}
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				b := make([]byte, len(request))
				if _, err = io.ReadFull(c, b); err == nil {
					if !bytes.Equal(b, request) {
						done <- io.ErrUnexpectedEOF
						return
					}
					_, err = c.Write(reply)
				}
				done <- err
			}()
			probe, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := probe.Addr().(*net.TCPAddr)
			if err := probe.Close(); err != nil {
				t.Fatal(err)
			}
			route := filepath.Join(t.TempDir(), "local.json")
			if err := os.WriteFile(route, []byte(`{"routing":{"rules":[{"type":"field","ip":["127.0.0.1/32"],"outboundTag":"direct"}]}}`), 0600); err != nil {
				t.Fatal(err)
			}
			users := []model.UserSpec{
				{ID: 101, UUID: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"},
				{ID: 102, UUID: userUUID},
			}
			server := New(config.KernelConfig{Type: "xray", LogLevel: "error", CustomConfig: route})
			err = server.Start(&model.NodeSpec{Protocol: "shadowsocks", ListenIP: "127.0.0.1", ServerPort: addr.Port, Cipher: tc.cipher, ServerKey: tc.serverKey}, users, kernel.TLSCert{})
			if err != nil {
				t.Fatal(err)
			}
			defer server.Stop()
			method, err := shadowimpl.FetchMethod(tc.cipher, tc.password, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := net.DialTimeout("tcp4", addr.String(), 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			if err := raw.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			conn, err := method.DialConn(raw, MData.ParseSocksaddr(backend.Addr().String()))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.Write(request); err != nil {
				t.Fatal(err)
			}
			response := make([]byte, len(reply))
			if _, err := io.ReadFull(conn, response); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(response, reply) {
				t.Fatal("wrong reply")
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				traffic, _, _, err := server.GetUserTraffic(context.Background())
				want := [2]int64{int64(len(request)), int64(len(reply))}
				if err != nil || traffic[users[1].ID] != want || traffic[users[0].ID] != [2]int64{} {
					t.Fatalf("poll %d: traffic=%v err=%v, want only user %d with %v", i, traffic, err, users[1].ID, want)
				}
			}
		})
	}
}
