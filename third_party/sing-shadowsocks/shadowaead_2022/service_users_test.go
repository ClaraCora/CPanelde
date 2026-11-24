package shadowaead_2022

import (
	"bytes"
	"testing"

	"lukechampine.com/blake3"
)

func TestUpdateKeepsPreviousCredentialsOnFailure(t *testing.T) {
	serverKey := bytes.Repeat([]byte{1}, 16)
	s, err := NewMultiService[string]("2022-blake3-aes-128-gcm", serverKey, 1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	key := bytes.Repeat([]byte{2}, 16)
	digest := blake3.Sum512(key)
	var hash [16]byte
	copy(hash[:], digest[:])
	if err = s.UpdateUsers([]string{"old"}, [][]byte{key}); err != nil {
		t.Fatal(err)
	}
	key[0] = 3
	if err = s.UpdateUsers([]string{"new", "bad"}, [][]byte{key, {1}}); err == nil {
		t.Fatal("invalid replacement accepted")
	}
	user, psk, block, ok := s.lookupUser(hash)
	if !ok || user != "old" || psk[0] != 2 || block == nil {
		t.Fatal("failed update or caller-owned memory changed the published credential")
	}
	if err = s.UpdateUsers(nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok = s.lookupUser(hash); ok {
		t.Fatal("withdrawn credential remains published")
	}
	if psk[0] != 2 {
		t.Fatal("clearing users changed an active connection key")
	}
}
