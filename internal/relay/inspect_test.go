package relay

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/HelgeSverre/agentline/internal/store"
)

func TestFaviconRoute(t *testing.T) {
	f := newFixture(t)
	resp, err := http.Get(f.server.URL + "/favicon.svg")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "image/svg+xml") || !strings.Contains(string(body), "<svg") {
		t.Fatalf("favicon: status=%d type=%q body=%q", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}
}

func TestJoinRejectsInjectedTokenAndSetsNoIndex(t *testing.T) {
	f := newFixture(t)
	req, _ := http.NewRequest(http.MethodGet, f.server.URL+"/join/bad%0A%60%60%60%0Ainjected", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed join token status = %d, want 400", resp.StatusCode)
	}

	_, _, invite := f.room()
	htmlReq, _ := http.NewRequest(http.MethodGet, f.server.URL+"/join/"+invite, nil)
	htmlReq.Header.Set("Accept", "text/html")
	htmlResp, err := http.DefaultClient.Do(htmlReq)
	if err != nil {
		t.Fatal(err)
	}
	htmlBody, _ := io.ReadAll(htmlResp.Body)
	htmlResp.Body.Close()
	if htmlResp.StatusCode != http.StatusOK || htmlResp.Header.Get("X-Robots-Tag") != "noindex, noarchive" {
		t.Fatalf("join html headers: status=%d robots=%q", htmlResp.StatusCode, htmlResp.Header.Get("X-Robots-Tag"))
	}
	if !strings.Contains(string(htmlBody), `command="--copy"`) || !strings.Contains(string(htmlBody), `href="/favicon.svg"`) {
		t.Fatalf("join html missing copy button or favicon: %s", htmlBody)
	}
}

func TestClientIPPrefersFlyClientIPWhenProxyTrusted(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "192.0.2.4:1234"
	r.Header.Set("X-Forwarded-For", "198.51.100.7")
	r.Header.Set("Fly-Client-IP", "203.0.113.42")
	if got := clientIP(r, true); got != "203.0.113.42" {
		t.Fatalf("Fly-Client-IP = %q, want 203.0.113.42", got)
	}
}

func TestInspectPageAndHTMLErrors(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	s, err := store.OpenSQLite(t.TempDir()+"/relay.db", clock)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(NewHandler(s, Config{PublicURL: "https://relay.example"}, clock))
	t.Cleanup(func() { ts.Close(); s.Close() })

	created, err := s.CreateRoom(context.Background(), store.CreateRoomParams{Name: "amber-fox", CreatorName: "alice", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}

	// Waiting for peer before anyone joins.
	resp, body := getHTML(t, ts.URL+"/inspect/"+created.InspectToken)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Waiting for peer") || !strings.Contains(body, "alice (1)") {
		t.Fatalf("initial inspect: status=%d body=%s", resp.StatusCode, body)
	}
	if strings.Contains(body, "cdn.jsdelivr.net") {
		t.Fatal("inspect page should not depend on external jsdelivr CDN")
	}

	// Second participant joins and sends a private message.
	now = now.Add(time.Second)
	bob, err := s.ClaimInvite(context.Background(), created.InviteToken, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(context.Background(), store.AppendParams{
		RoomID: created.Room.ID, ParticipantID: created.Creator.ID,
		MessageID: "m1", Body: "secret note", To: bob.Participant.ID, Kind: "message",
	}); err != nil {
		t.Fatal(err)
	}
	resp, body = getHTML(t, ts.URL+"/inspect/"+created.InspectToken)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Active") || !strings.Contains(body, "alice, bob (2)") || !strings.Contains(body, "private &rarr; bob") {
		t.Fatalf("active inspect: status=%d body=%s", resp.StatusCode, body)
	}

	// Unknown token returns themed HTML 404 for browsers and JSON 404 for API clients.
	resp, body = getHTML(t, ts.URL+"/inspect/missing-token")
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(resp.Header.Get("Content-Type"), "text/html") || !strings.Contains(body, "Inspection link not found") {
		t.Fatalf("browser 404: status=%d type=%q body=%s", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}
	apiResp, err := http.Get(ts.URL + "/inspect/missing-token")
	if err != nil {
		t.Fatal(err)
	}
	var errJSON map[string]any
	json.NewDecoder(apiResp.Body).Decode(&errJSON)
	apiResp.Body.Close()
	assertError(t, apiResp, errJSON, http.StatusNotFound, "inspect_not_found")

	// Expired room returns themed HTML 410 for browsers.
	now = now.Add(2 * time.Hour)
	resp, body = getHTML(t, ts.URL+"/inspect/"+created.InspectToken)
	if resp.StatusCode != http.StatusGone || !strings.Contains(body, "This room has expired") {
		t.Fatalf("browser 410: status=%d body=%s", resp.StatusCode, body)
	}
}

func TestInspectEventsStreamsSnapshotLiveUpdatesAndEndsOnDone(t *testing.T) {
	f := newFixture(t)
	created, err := f.store.CreateRoom(context.Background(), store.CreateRoomParams{Name: "live-room", CreatorName: "alice", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.server.URL+"/inspect/"+created.InspectToken+"/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("events: status=%d type=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	lines := make(chan string, 256)
	go func() {
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		close(lines)
	}()

	waitFor := func(needle string) {
		t.Helper()
		var seen strings.Builder
		for {
			select {
			case line, ok := <-lines:
				if !ok {
					t.Fatalf("SSE stream closed before seeing %q; saw:\n%s", needle, seen.String())
				}
				seen.WriteString(line)
				seen.WriteByte('\n')
				if strings.Contains(seen.String(), needle) {
					return
				}
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %q; saw:\n%s", needle, seen.String())
			}
		}
	}

	// Initial snapshot has Waiting for peer.
	waitFor("Waiting for peer")

	// Peer joins via HTTP handler so notify fires.
	bobID, bobToken := f.join(created.InviteToken, "bob")
	_ = bobID
	waitFor("alice, bob (2)")

	// Peer sends a message.
	f.request(http.MethodPost, "/api/rooms/"+created.Room.ID+"/messages", bobToken, map[string]string{"id": "live-1", "body": "hello from sse"})
	waitFor("hello from sse")

	// Peer closes the room; connection pill updates to Ended and stream closes cleanly.
	f.request(http.MethodPost, "/api/rooms/"+created.Room.ID+"/done", bobToken, map[string]string{"id": "live-done"})
	waitFor(`data-state="ended"`)
	for range lines {
	}
}

func TestServePeriodicCleanupDeletesExpiredRooms(t *testing.T) {
	oldInterval := cleanupInterval
	cleanupInterval = 15 * time.Millisecond
	t.Cleanup(func() { cleanupInterval = oldInterval })

	s, err := store.OpenSQLite(":memory:", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	created, err := s.CreateRoom(context.Background(), store.CreateRoomParams{Name: "short", CreatorName: "alice", TTL: 30 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, ln, NewHandler(s, Config{}, time.Now), s) }()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, err := s.GetRoom(context.Background(), created.Room.ID)
		if err == store.ErrRoomNotFound {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := s.GetRoom(context.Background(), created.Room.ID); err != store.ErrRoomNotFound {
		t.Fatalf("expired room was not purged by periodic cleanup: err=%v", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func getHTML(t *testing.T, url string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Accept", "text/html")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}
