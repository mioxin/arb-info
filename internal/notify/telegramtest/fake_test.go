package telegramtest

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
)

// A fault for one chat leaves the other chats alone, and a call records a
// message only when it created one: a refused call did not, a call whose
// answer was lost did.
func TestFaultPerChat(t *testing.T) {
	fake := New()
	server := httptest.NewServer(fake)
	defer server.Close()
	send := func(chat int64) int {
		resp, err := http.PostForm(server.URL+"/botX/sendMessage", url.Values{"chat_id": {strconv.FormatInt(chat, 10)}})
		if err != nil {
			return 0
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	fake.Queue(Fault{Method: "sendMessage", ChatID: 1, Status: http.StatusTooManyRequests, RetryAfter: 1})
	fake.Queue(Fault{Method: "sendMessage", ChatID: 1, Lost: true})
	want := []struct {
		chat    int64
		status  int // 0: no answer
		message bool
	}{{2, 200, true}, {1, 429, false}, {1, 0, true}, {1, 200, true}}
	for i, w := range want {
		if got := send(w.chat); got != w.status {
			t.Errorf("call %d to chat %d: status %d, want %d", i, w.chat, got, w.status)
		}
		if got := fake.Calls()[i]; got.ChatID != w.chat || (got.MessageID != 0) != w.message {
			t.Errorf("call %d recorded as %+v, want a message: %v", i, got, w.message)
		}
	}
}
