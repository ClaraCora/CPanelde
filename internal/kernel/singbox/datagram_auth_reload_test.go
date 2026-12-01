//go:build with_quic

package singbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/ClaraCora/CPanelde/internal/cert"
	"github.com/ClaraCora/CPanelde/internal/config"
	"github.com/ClaraCora/CPanelde/internal/kernel"
	"github.com/ClaraCora/CPanelde/internal/model"
	"github.com/gofrs/uuid/v5"
	singtls "github.com/sagernet/sing-box/common/tls"
	singlog "github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-quic/hysteria2"
	"github.com/sagernet/sing-quic/tuic"
	ss "github.com/sagernet/sing-shadowsocks"
	"github.com/sagernet/sing-shadowsocks/shadowaead"
	"github.com/sagernet/sing-shadowsocks/shadowaead_2022"
	sm "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

type reloadTestClient interface {
	DialConn(context.Context, sm.Socksaddr) (net.Conn, error)
	ListenPacket(context.Context) (net.PacketConn, error)
	CloseWithError(error) error
}

type reloadSSClient struct {
	method ss.Method
	addr   sm.Socksaddr
}

func (c reloadSSClient) DialConn(ctx context.Context, destination sm.Socksaddr) (net.Conn, error) {
	conn, err := N.SystemDialer.DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return nil, err
	}
	return c.method.DialEarlyConn(conn, destination), nil
}

func (c reloadSSClient) ListenPacket(ctx context.Context) (net.PacketConn, error) {
	conn, err := N.SystemDialer.DialContext(ctx, "udp", c.addr)
	if err != nil {
		return nil, err
	}
	return c.method.DialPacketConn(conn), nil
}
func (reloadSSClient) CloseWithError(error) error { return nil }

func TestDatagramProtocolAuthenticationDuringUserHotSwap(t *testing.T) {
	ctx := t.Context()
	certs := cert.NewManager(config.CertConfig{CertMode: "self", Domain: "localhost", CertDir: t.TempDir()})
	if err := certs.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer certs.Stop()
	pair := certs.TLSCert()
	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	go func() {
		for {
			conn, err := tcp.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	go func() {
		var packet [512]byte
		for {
			n, addr, err := udp.ReadFrom(packet[:])
			if err != nil {
				return
			}
			reply := packet[:n]
			if string(reply) == "peer" {
				reply = []byte(addr.String())
			}
			_, _ = udp.WriteTo(reply, addr)
		}
	}()
	for _, protocol := range []string{"tuic", "hysteria", "aes-128-gcm", "2022-blake3-aes-128-gcm"} {
		t.Run(protocol, func(t *testing.T) {
			node := &model.NodeSpec{Protocol: protocol, Version: 2, ListenIP: "127.0.0.1", ServerName: "localhost", CustomRoutes: []map[string]any{{"ip_cidr": []string{"127.0.0.1/32"}, "outbound": "direct"}}}
			if protocol != "tuic" && protocol != "hysteria" {
				node.Protocol = "shadowsocks"
				node.Cipher = protocol
				var key [16]byte
				rand.Read(key[:])
				node.ServerKey = base64.StdEncoding.EncodeToString(key[:])
			}
			stable := uuid.Must(uuid.NewV4())
			rotating := model.UserSpec{ID: 2, UUID: uuid.Must(uuid.NewV4()).String()}
			other := model.UserSpec{ID: 2, UUID: uuid.Must(uuid.NewV4()).String()}
			member := model.UserSpec{ID: 1, UUID: stable.String()}
			usersA := []model.UserSpec{member, rotating}
			usersB := []model.UserSpec{other, member}
			k := New(config.KernelConfig{Type: "singbox", LogLevel: "error"})
			var address sm.Socksaddr
			for attempt := 1; ; attempt++ {
				reservation, err := net.ListenPacket("udp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				address = sm.SocksaddrFromNet(reservation.LocalAddr())
				reservation.Close()
				node.ServerPort = int(address.Port)
				// Shadowsocks binds both TCP and UDP. Another process can own the
				// TCP port or take the reservation before the real listener opens.
				err = k.Start(node, usersA, pair)
				if err == nil {
					break
				}
				if !errors.Is(err, syscall.EADDRINUSE) || attempt >= 10 {
					t.Fatal(err)
				}
			}
			defer k.Stop()
			newClient := func() reloadTestClient {
				t.Helper()
				logger := singlog.NewNOPFactory().NewLogger("test")
				clientTLS, err := singtls.NewClient(ctx, logger, "localhost", option.OutboundTLSOptions{Enabled: true, ALPN: []string{"h3"}, Certificate: []string{string(pair.CertPEM)}})
				if err != nil {
					t.Fatal(err)
				}
				var c reloadTestClient
				switch protocol {
				case "tuic":
					c, err = tuic.NewClient(tuic.ClientOptions{Context: ctx, Dialer: N.SystemDialer, ServerAddress: address, TLSConfig: clientTLS, UUID: stable, Password: stable.String()})
				case "hysteria":
					c, err = hysteria2.NewClient(hysteria2.ClientOptions{Context: ctx, Dialer: N.SystemDialer, ServerAddress: address, TLSConfig: clientTLS, Logger: logger, Password: stable.String()})
				default:
					var method ss.Method
					if userKey, ok := kernel.SS2022UserKey(protocol, stable.String()); ok {
						method, err = shadowaead_2022.NewWithPassword(protocol, node.ServerKey+":"+userKey, nil)
					} else {
						method, err = shadowaead.New(protocol, nil, stable.String())
					}
					c = reloadSSClient{method, address}
				}
				if err != nil {
					t.Fatal(err)
				}
				return c
			}
			probe := func(client reloadTestClient) {
				t.Helper()
				deadline := time.Now().Add(5 * time.Second)
				c, err := client.DialConn(ctx, sm.SocksaddrFromNet(tcp.Addr()))
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				_ = c.SetDeadline(deadline)
				payload := []byte("reload")
				if _, err = c.Write(payload); err != nil {
					t.Fatal(err)
				}
				answer := make([]byte, len(payload))
				if _, err = io.ReadFull(c, answer); err != nil || !bytes.Equal(payload, answer) {
					t.Fatalf("TCP echo %q: %v", answer, err)
				}
				pc, err := client.ListenPacket(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer pc.Close()
				_ = pc.SetReadDeadline(deadline)
				if _, err = pc.WriteTo(payload, udp.LocalAddr()); err != nil {
					t.Fatal(err)
				}
				var data [256]byte
				n, _, err := pc.ReadFrom(data[:])
				if err != nil || !bytes.Equal(data[:n], payload) {
					t.Fatalf("UDP echo %q: %v", data[:n], err)
				}
			}
			established := newClient()
			defer established.CloseWithError(net.ErrClosed)
			probe(established)
			session, err := established.ListenPacket(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			peer := func() string {
				t.Helper()
				_ = session.SetReadDeadline(time.Now().Add(5 * time.Second))
				if _, err := session.WriteTo([]byte("peer"), udp.LocalAddr()); err != nil {
					t.Fatal(err)
				}
				var reply [128]byte
				n, _, err := session.ReadFrom(reply[:])
				if err != nil {
					t.Fatal(err)
				}
				return string(reply[:n])
			}
			before := peer()
			if _, _, err = k.UpdateUsers(usersB); err != nil {
				t.Fatal(err)
			}
			if after := peer(); after != before {
				t.Fatalf("active UDP session changed from %s to %s", before, after)
			}
			probe(established)
			stop := make(chan struct{})
			updated := make(chan error, 1)
			go func() {
				for {
					for _, users := range [][]model.UserSpec{usersA, usersB} {
						select {
						case <-stop:
							updated <- nil
							return
						default:
						}
						if _, _, err := k.UpdateUsers(users); err != nil {
							updated <- err
							return
						}
					}
				}
			}()
			func() {
				defer func() {
					close(stop)
					if err := <-updated; err != nil {
						t.Error(err)
					}
				}()
				for i := 0; i < 5; i++ {
					client := newClient()
					func() { defer client.CloseWithError(net.ErrClosed); probe(client) }()
				}
			}()
			traffic, _, _, err := k.GetUserTraffic(ctx)
			if err != nil || traffic[1][0] == 0 || traffic[1][1] == 0 || traffic[2] != [2]int64{} {
				t.Fatalf("unexpected traffic attribution: %v, %v", traffic, err)
			}
		})
	}
}
