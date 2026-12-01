package singbox

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	httpproxy "github.com/sagernet/sing/protocol/http"
)

func TestHTTPProxyLimitsEachHeaderAndReadsFullBody(t *testing.T) {
	body := strings.Repeat("b", http.DefaultMaxHeaderBytes+1)
	header := fmt.Sprintf("POST http://example.test/ HTTP/1.1\r\nHost: example.test\r\nContent-Length: %d\r\n\r\n", len(body))
	nextRequest := "GET http://example.test/ HTTP/1.1\r\nHost: example.test\r\n\r\n"
	reader := httpproxy.NewReader(io.MultiReader(strings.NewReader(header), strings.NewReader(body), strings.NewReader(nextRequest)))
	req, err := reader.ReadRequest()
	if err != nil {
		t.Fatal(err)
	}
	n, err := io.Copy(io.Discard, req.Body)
	if err != nil || n != int64(len(body)) {
		t.Fatalf("body bytes = %d, error = %v", n, err)
	}
	if _, err := reader.ReadRequest(); err != nil {
		t.Fatalf("next request: %v", err)
	}
	_, err = httpproxy.NewReader(strings.NewReader("GET / HTTP/1.1\r\nX-Test: " + body + "\r\n\r\n")).ReadRequest()
	if err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("wanted explicit header limit rejection, got %v", err)
	}
}
