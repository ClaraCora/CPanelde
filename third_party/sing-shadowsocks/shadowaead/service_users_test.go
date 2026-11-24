package shadowaead

import (
	"bytes"
	"testing"
)

func TestUpdatePublishesCompleteMethods(t *testing.T) {
	s, err := NewMultiService[string]("aes-128-gcm", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	key := bytes.Repeat([]byte{1}, 16)
	if err = s.UpdateUsers([]string{"old"}, [][]byte{key}); err != nil {
		t.Fatal(err)
	}
	old := s.methods()
	key[0] = 2
	if old["old"].key[0] != 1 {
		t.Fatal("credential references caller-owned memory")
	}
	if err = s.UpdateUsersWithPasswords([]string{"new", "bad"}, []string{"ok", ""}); err == nil {
		t.Fatal("empty password accepted")
	}
	if len(s.methods()) != 1 || s.methods()["old"] != old["old"] {
		t.Fatal("failed replacement changed current methods")
	}
	if err = s.UpdateUsersWithPasswords([]string{"new"}, []string{"ok"}); err != nil {
		t.Fatal(err)
	}
	if old["old"] == nil || s.methods()["old"] != nil || s.methods()["new"] == nil {
		t.Fatal("handshake and new connection did not keep independent revisions")
	}
}
