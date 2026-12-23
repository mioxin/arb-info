// Package telegramtest is an in-process Bot API double for tests and for
// cmd/telegram-fake. It implements only the methods the notifier calls,
// keeps a little chat state (members, the channel's privacy, the bot's
// rights), records every call, feeds getUpdates, and injects faults: an
// error status with a description and retry_after, a lost response (the
// call takes effect, then the connection is dropped), a delay, or a raw
// result.
//
// Control endpoints (synthetic data only, loopback use):
//
//	POST /control/fault   queue a Fault (JSON)
//	POST /control/clear   drop every queued fault
//	POST /control/update  queue a raw update for getUpdates
//	POST /control/chat    set a chat's username: {"chat_id":-100,"username":"public"}
//	POST /control/rights  set the bot's administrator rights (Rights, JSON)
//	POST /control/member  set a member status: {"chat_id":-100,"user_id":7,"status":"member"}
//	GET  /control/calls   list the recorded calls
package telegramtest

import (
	"encoding/json"
	"net/http"
	"path"
	"strconv"
	"sync"
	"time"
)

// BotID is the fake bot's user ID.
const BotID = 1

// Fault is an injected answer for the next calls of a method.
type Fault struct {
	// Method is the Bot API method; empty matches every method.
	Method string `json:"method"`
	// ChatID is the chat of the call; 0 matches every chat.
	ChatID      int64  `json:"chat_id"`
	Status      int    `json:"status"`
	Description string `json:"description"`
	RetryAfter  int    `json:"retry_after"`
	// Lost applies the call, then drops the connection without an answer.
	Lost    bool            `json:"lost"`
	DelayMS int             `json:"delay_ms"`
	Result  json.RawMessage `json:"result"`
	// Times is how many calls the fault answers: 0 means one, a negative
	// value means every call until Clear.
	Times int `json:"times"`
}

// Rights are the bot's administrator rights in every chat.
type Rights struct {
	Status             string `json:"status"`
	CanPostMessages    bool   `json:"can_post_messages"`
	CanInviteUsers     bool   `json:"can_invite_users"`
	CanRestrictMembers bool   `json:"can_restrict_members"`
}

// Call is one recorded Bot API call.
type Call struct {
	Method string `json:"method"`
	ChatID int64  `json:"chat_id,omitempty"`
	UserID int64  `json:"user_id,omitempty"`
	Text   string `json:"text,omitempty"`
	// InviteLink is the link a revokeChatInviteLink names.
	InviteLink string `json:"invite_link,omitempty"`
	// MessageID is the message a sendMessage created, also when its answer
	// was lost; 0 when the call was refused.
	MessageID int64     `json:"message_id,omitempty"`
	At        time.Time `json:"at"`
}

type memberKey struct{ chat, user int64 }

// Fake is the Bot API double; it is an http.Handler.
type Fake struct {
	mu        sync.Mutex
	calls     []Call
	faults    []Fault
	updates   []json.RawMessage
	members   map[memberKey]string
	usernames map[int64]string
	rights    Rights
	messages  int64
	// inFlight counts the running calls per chat; maxInFlight is the
	// highest count any chat reached.
	inFlight    map[int64]int
	maxInFlight int
}

// New returns a fake whose bot is an administrator with every right.
func New() *Fake {
	return &Fake{
		members: make(map[memberKey]string), usernames: make(map[int64]string), inFlight: make(map[int64]int),
		rights: Rights{Status: "administrator", CanPostMessages: true, CanInviteUsers: true, CanRestrictMembers: true},
	}
}

// Queue adds a fault.
func (f *Fake) Queue(v Fault) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.faults = append(f.faults, v)
}

// Clear drops every queued fault.
func (f *Fake) Clear() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.faults = nil
}

// Update queues a raw update for getUpdates.
func (f *Fake) Update(raw json.RawMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates = append(f.updates, raw)
}

// SetUsername makes a chat public (a non-empty username) or private.
func (f *Fake) SetUsername(chat int64, username string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usernames[chat] = username
}

// SetRights sets the bot's administrator rights.
func (f *Fake) SetRights(r Rights) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rights = r
}

// SetMember sets an account's status in a chat.
func (f *Fake) SetMember(chat, user int64, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.members[memberKey{chat, user}] = status
}

// Member is an account's status in a chat ("left" when unknown).
func (f *Fake) Member(chat, user int64) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.memberLocked(chat, user)
}

func (f *Fake) memberLocked(chat, user int64) string {
	if s := f.members[memberKey{chat, user}]; s != "" {
		return s
	}
	return "left"
}

// Calls returns the recorded calls, in order.
func (f *Fake) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Call(nil), f.calls...)
}

// Count is the number of recorded calls of a method.
func (f *Fake) Count(method string) int {
	n := 0
	for _, c := range f.Calls() {
		if c.Method == method {
			n++
		}
	}
	return n
}

// MaxInFlight is the highest number of concurrent calls any one chat saw.
func (f *Fake) MaxInFlight() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.maxInFlight
}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/control/fault":
		f.controlFault(w, r)
	case "/control/clear":
		f.controlClear(w, r)
	case "/control/update":
		f.controlUpdate(w, r)
	case "/control/chat":
		f.controlChat(w, r)
	case "/control/rights":
		f.controlRights(w, r)
	case "/control/member":
		f.controlMember(w, r)
	case "/control/calls":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(f.Calls())
	default:
		f.method(w, r)
	}
}

// method answers one Bot API call.
func (f *Fake) method(w http.ResponseWriter, r *http.Request) {
	name := path.Base(r.URL.Path)
	chat, _ := strconv.ParseInt(r.FormValue("chat_id"), 10, 64)
	user, _ := strconv.ParseInt(r.FormValue("user_id"), 10, 64)
	f.mu.Lock()
	f.calls = append(f.calls, Call{Method: name, ChatID: chat, UserID: user, Text: r.FormValue("text"),
		InviteLink: r.FormValue("invite_link"), At: time.Now()})
	f.inFlight[chat]++
	f.maxInFlight = max(f.maxInFlight, f.inFlight[chat])
	fault := f.takeFault(name, chat)
	var result any
	if fault.Status == 0 {
		result = f.apply(name, chat, user, r)
	}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inFlight[chat]--
		f.mu.Unlock()
	}()
	if fault.DelayMS > 0 {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Duration(fault.DelayMS) * time.Millisecond):
		}
	}
	if fault.Lost {
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = conn.Close()
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if fault.Status != 0 {
		w.WriteHeader(fault.Status)
		answer := map[string]any{"ok": false, "error_code": fault.Status, "description": fault.Description}
		if fault.RetryAfter > 0 {
			answer["parameters"] = map[string]int{"retry_after": fault.RetryAfter}
		}
		_ = json.NewEncoder(w).Encode(answer)
		return
	}
	if fault.Result != nil {
		result = fault.Result
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
}

// takeFault returns the first fault for the method and chat, consuming one
// use.
func (f *Fake) takeFault(method string, chat int64) Fault {
	for i, v := range f.faults {
		if v.Method != "" && v.Method != method || v.ChatID != 0 && v.ChatID != chat {
			continue
		}
		switch {
		case v.Times < 0:
		case v.Times > 1:
			f.faults[i].Times--
		default:
			f.faults = append(f.faults[:i], f.faults[i+1:]...)
		}
		return v
	}
	if method == "getUpdates" && len(f.updates) == 0 {
		// An idle long poll: answer empty after a short wait.
		return Fault{DelayMS: 100}
	}
	return Fault{}
}

// apply performs a successful call and returns its result.
func (f *Fake) apply(method string, chat, user int64, r *http.Request) any {
	key := memberKey{chat, user}
	switch method {
	case "getMe":
		return map[string]any{"id": BotID, "is_bot": true, "first_name": "QA", "username": "qa_bot"}
	case "sendMessage":
		f.messages++
		f.calls[len(f.calls)-1].MessageID = f.messages
		return map[string]any{"message_id": f.messages, "date": time.Now().Unix(), "chat": map[string]any{"id": chat, "type": "private"}}
	case "getChat":
		answer := map[string]any{"id": chat, "type": "channel", "title": "QA"}
		if u := f.usernames[chat]; u != "" {
			answer["username"] = u
		}
		return answer
	case "getChatMember":
		if user == BotID {
			return map[string]any{"status": f.rights.Status, "user": map[string]any{"id": user},
				"can_post_messages": f.rights.CanPostMessages, "can_invite_users": f.rights.CanInviteUsers,
				"can_restrict_members": f.rights.CanRestrictMembers}
		}
		return map[string]any{"status": f.memberLocked(chat, user), "user": map[string]any{"id": user}}
	case "getChatMemberCount":
		n := 2 // the owner and the bot
		for k, status := range f.members {
			if k.chat == chat && status != "left" && status != "kicked" {
				n++
			}
		}
		return n
	case "createChatInviteLink":
		return map[string]any{"invite_link": "https://t.me/+fake" + strconv.Itoa(len(f.calls)),
			"creates_join_request": r.FormValue("creates_join_request") == "true", "name": r.FormValue("name")}
	case "revokeChatInviteLink":
		return map[string]any{"invite_link": r.FormValue("invite_link"), "is_revoked": true}
	case "approveChatJoinRequest":
		f.members[key] = "member"
		return true
	case "declineChatJoinRequest":
		return true
	case "banChatMember":
		f.members[key] = "kicked"
		return true
	case "unbanChatMember":
		if f.members[key] == "kicked" || r.FormValue("only_if_banned") != "true" {
			f.members[key] = "left"
		}
		return true
	case "getUpdates":
		return f.pendingUpdates(r)
	case "deleteWebhook":
		if r.FormValue("drop_pending_updates") == "true" {
			f.updates = nil
		}
		return true
	}
	return nil
}

// pendingUpdates returns the queued updates at or after the poll's offset
// and forgets the confirmed ones.
func (f *Fake) pendingUpdates(r *http.Request) []json.RawMessage {
	offset, _ := strconv.ParseInt(r.FormValue("offset"), 10, 64)
	pending := make([]json.RawMessage, 0, len(f.updates))
	for _, raw := range f.updates {
		var u struct {
			ID int64 `json:"update_id"`
		}
		if json.Unmarshal(raw, &u) == nil && u.ID >= offset {
			pending = append(pending, raw)
		}
	}
	f.updates = pending
	return pending
}

func decodeControl(w http.ResponseWriter, r *http.Request, v any) bool {
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(v) != nil {
		http.Error(w, "invalid control request", http.StatusBadRequest)
		return false
	}
	return true
}

func (f *Fake) controlFault(w http.ResponseWriter, r *http.Request) {
	var v Fault
	if decodeControl(w, r, &v) {
		f.Queue(v)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (f *Fake) controlClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "invalid control request", http.StatusBadRequest)
		return
	}
	f.Clear()
	w.WriteHeader(http.StatusNoContent)
}

func (f *Fake) controlUpdate(w http.ResponseWriter, r *http.Request) {
	var v json.RawMessage
	if decodeControl(w, r, &v) {
		f.Update(v)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (f *Fake) controlChat(w http.ResponseWriter, r *http.Request) {
	var v struct {
		ChatID   int64  `json:"chat_id"`
		Username string `json:"username"`
	}
	if decodeControl(w, r, &v) {
		f.SetUsername(v.ChatID, v.Username)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (f *Fake) controlRights(w http.ResponseWriter, r *http.Request) {
	var v Rights
	if decodeControl(w, r, &v) {
		f.SetRights(v)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (f *Fake) controlMember(w http.ResponseWriter, r *http.Request) {
	var v struct {
		ChatID int64  `json:"chat_id"`
		UserID int64  `json:"user_id"`
		Status string `json:"status"`
	}
	if decodeControl(w, r, &v) {
		f.SetMember(v.ChatID, v.UserID, v.Status)
		w.WriteHeader(http.StatusNoContent)
	}
}
