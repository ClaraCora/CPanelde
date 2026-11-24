package hysteria2

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sagernet/sing-quic/hysteria2/internal/protocol"
	"github.com/sagernet/sing/common/logger"
)

func TestSessionPublishesUserOnlyAfterNegotiation(t *testing.T) {
	service := &Service[string]{receiveBPS: 1000, ignoreClientBandwidth: true, logger: logger.NOP(), masqueradeHandler: http.NotFoundHandler()}
	service.UpdateUsers([]string{"old"}, []string{"one"})
	session := &serverSession[string]{Service: service}
	r := httptest.NewRequest(http.MethodPost, "https://"+protocol.URLHost+protocol.URLPath, nil)
	protocol.AuthRequestToHeader(r.Header, protocol.AuthRequest{Auth: "one", Rx: 0})
	w := httptest.NewRecorder()
	session.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound || session.authUser.Load() != nil {
		t.Fatal("unsuccessful bandwidth negotiation published a session identity")
	}
	user, _ := service.lookupUser("one")
	session.authUser.Store(&user)
	service.UpdateUsers([]string{"other"}, []string{"two"})
	w = httptest.NewRecorder()
	session.ServeHTTP(w, r)
	if w.Code != protocol.StatusAuthOK || *session.authUser.Load() != "old" {
		t.Fatal("established session changed identity after account update")
	}
	if _, ok := service.lookupUser("one"); ok {
		t.Fatal("withdrawn account remains available to new sessions")
	}
}
