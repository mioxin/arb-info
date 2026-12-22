package access

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// TestInvitationListHasNoTokenMaterial lists invitations in every state
// over HTTP as an admin and checks that neither a token nor its hash is
// served, and that members cannot list.
func TestInvitationListHasNoTokenMaterial(t *testing.T) {
	s, pool := testService(t)
	adminName := name("a")
	if _, err := s.Register(t.Context(), invite(t, s, RoleAdmin), adminName, password); err != nil {
		t.Fatal(err)
	}
	admin := login(t, s, adminName)
	issue := func(ttl time.Duration) Invitation {
		inv, err := s.CreateInvitation(t.Context(), admin.UserID, RoleMember, []string{GrantBot, GrantAPI}, ttl)
		if err != nil {
			t.Fatal(err)
		}
		return inv
	}
	active, consumed, revoked, expired := issue(time.Hour), issue(time.Hour), issue(time.Hour), issue(time.Second)
	if _, err := s.Register(t.Context(), consumed.Token, name("c"), password); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeInvitation(t.Context(), admin.UserID, revoked.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // expired's one-second TTL passes

	h := Handler(HTTPConfig{Service: s, InsecureCookies: true})
	list := func(user string) *httptest.ResponseRecorder {
		sess, err := s.Login(t.Context(), user, password)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("GET", "/v1/admin/invitations", nil)
		r.AddCookie(&http.Cookie{Name: InsecureCookie, Value: sess.Token})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	memberName, _ := member(t, s)
	if w := list(memberName); w.Code != http.StatusForbidden {
		t.Fatalf("member listed invitations: %d", w.Code)
	}
	w := list(adminName)
	if w.Code != http.StatusOK {
		t.Fatalf("admin list: %d %s", w.Code, w.Body)
	}
	body := w.Body.String()
	if strings.Contains(body, InvitationPrefix) {
		t.Fatalf("the list contains token material: %s", body)
	}
	var hashes [][]byte
	rows, err := pool.Query(t.Context(), `SELECT token_hash FROM arb.invitations WHERE invitation_id = ANY($1)`,
		[]pgtype.UUID{active.ID, consumed.ID, revoked.ID, expired.ID})
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var h []byte
		if err := rows.Scan(&h); err != nil {
			t.Fatal(err)
		}
		hashes = append(hashes, h)
	}
	if rows.Err() != nil || len(hashes) != 4 {
		t.Fatalf("token hashes: %d, %v", len(hashes), rows.Err())
	}
	for _, h := range hashes {
		if strings.Contains(body, hex.EncodeToString(h)) || strings.Contains(strings.ToLower(body), "hash") {
			t.Fatalf("the list contains a token hash: %s", body)
		}
	}
	var got []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	status := map[string]string{}
	for _, inv := range got {
		for k := range inv {
			switch k {
			case "invitation_id", "role", "grants", "created_at", "expires_at", "status":
			default:
				t.Fatalf("unexpected field %q in %v", k, inv)
			}
		}
		status[inv["invitation_id"].(string)] = inv["status"].(string)
	}
	for id, want := range map[pgtype.UUID]string{active.ID: "active", consumed.ID: "consumed", revoked.ID: "revoked", expired.ID: "expired"} {
		if status[id.String()] != want {
			t.Errorf("invitation %s: status %q, want %q", id, status[id.String()], want)
		}
	}
}
