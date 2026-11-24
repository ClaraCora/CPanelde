package tuic

import (
	"sync"
	"testing"
)

func TestAuthenticatedUserSurvivesReplacement(t *testing.T) {
	service := new(Service[string])
	ids := [][16]byte{{1}, {2}}
	service.UpdateUsers([]string{"same", "same"}, ids, []string{"first", "second"})
	first, ok := service.lookupUser(ids[0])
	if !ok || first.password != "first" {
		t.Fatalf("first UUID lost its credential: %#v", first)
	}
	session := &serverSession[string]{Service: service, authDone: make(chan struct{})}
	var wg sync.WaitGroup
	wins := make(chan string, 2)
	for _, name := range []string{"old", "new"} {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			if session.finishAuthentication(name) {
				wins <- name
			}
		}(name)
	}
	wg.Wait()
	close(wins)
	<-session.authDone
	if len(wins) != 1 || <-wins != session.authUser {
		t.Fatal("session identity was not published exactly once")
	}
	service.UpdateUsers([]string{"replacement"}, ids[:1], []string{"other"})
	if first.user != "same" || first.password != "first" {
		t.Fatal("credential already in use changed")
	}
	if _, ok := service.lookupUser(ids[1]); ok {
		t.Fatal("withdrawn UUID remains published")
	}
}
