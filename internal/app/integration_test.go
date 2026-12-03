package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/movie-picker-backend/internal/catalog"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

func TestRoomFlowPostgres(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set TEST_DATABASE_URL for PostgreSQL integration test")
	}
	cfg, e := pgx.ParseConfig(url)
	if e != nil || !strings.HasSuffix(cfg.Database, "_test") {
		t.Fatal("TEST_DATABASE_URL must point to a database whose name ends in _test")
	}
	db, e := sql.Open("pgx", url)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	goose.SetBaseFS(os.DirFS("../../cmd/server"))
	if e = goose.SetDialect("postgres"); e != nil {
		t.Fatal(e)
	}
	if e = goose.Up(db, "migrations"); e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec("TRUNCATE room_events,matches,votes,room_movies,room_members,rooms,watch_history,pin_attempts,users RESTART IDENTITY CASCADE"); e != nil {
		t.Fatal(e)
	}
	pool, e := pgxpool.New(context.Background(), url)
	if e != nil {
		t.Fatal(e)
	}
	defer pool.Close()
	srv := httptest.NewServer(New(pool, catalog.Mock{}, "abcdefghijklmnopqrstuvwxyz012345", nil).Router())
	defer srv.Close()
	call := func(method, path, token, body string) (int, map[string]any) {
		t.Helper()
		req, e := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if e != nil {
			t.Fatal(e)
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		data := map[string]any{}
		_ = json.NewDecoder(resp.Body).Decode(&data)
		return resp.StatusCode, data
	}
	unique := strings.ReplaceAll(t.Name(), "/", "-")
	status, host := call("POST", "/api/auth/register", "", fmt.Sprintf(`{"email":"host-%s@example.com","password":"password123"}`, unique))
	if status != 201 {
		t.Fatalf("register host: %d %v", status, host)
	}
	status, guest := call("POST", "/api/auth/register", "", fmt.Sprintf(`{"email":"guest-%s@example.com","password":"password123"}`, unique))
	if status != 201 {
		t.Fatalf("register guest: %d %v", status, guest)
	}
	ht := host["access_token"].(string)
	gt := guest["access_token"].(string)
	if code, _ := call("POST", "/api/history", ht, `{"movie_id":1}`); code != 204 {
		t.Fatalf("host history: %d", code)
	}
	if code, _ := call("POST", "/api/history", gt, `{"movie_id":2}`); code != 204 {
		t.Fatalf("guest history: %d", code)
	}
	status, room := call("POST", "/api/rooms", ht, `{"genres":[],"year_from":0,"year_to":0,"min_rating":0,"exclude_watched":true}`)
	if status != 201 {
		t.Fatalf("create: %d %v", status, room)
	}
	id := int64(room["id"].(float64))
	path := fmt.Sprintf("/api/rooms/%d", id)
	status, _ = call("POST", "/api/rooms/join-link", gt, fmt.Sprintf(`{"invite_token":%q}`, room["invite_token"]))
	if status != 200 {
		t.Fatalf("join: %d", status)
	}
	if code, _ := call("POST", path+"/start", gt, ""); code != 403 {
		t.Fatalf("guest start: %d", code)
	}
	status, started := call("POST", path+"/start", ht, "")
	if status != 200 || started["movie_count"].(float64) != 3 {
		t.Fatalf("start: %d %v", status, started)
	}
	status, state := call("GET", path+"/", gt, "")
	if status != 200 || len(state["movies"].([]any)) != 3 {
		t.Fatalf("state: %d %v", status, state)
	}
	if code, _ := call("POST", "/api/rooms/join-link", gt, fmt.Sprintf(`{"invite_token":%q}`, room["invite_token"])); code != 404 {
		t.Fatalf("late join: %d", code)
	}
	wsURL := strings.Replace(srv.URL, "http://", "ws://", 1) + path + "/ws?after=" + strconv.FormatInt(int64(state["last_event_id"].(float64)), 10)
	headers := http.Header{"Authorization": []string{"Bearer " + gt}}
	conn, _, e := websocket.DefaultDialer.Dial(wsURL, headers)
	if e != nil {
		t.Fatal(e)
	}
	defer conn.Close()
	vote := `{"movie_id":3,"choice":"like"}`
	var wg sync.WaitGroup
	wg.Add(2)
	codes := make([]int, 2)
	go func() { defer wg.Done(); codes[0], _ = call("POST", path+"/votes", ht, vote) }()
	go func() { defer wg.Done(); codes[1], _ = call("POST", path+"/votes", gt, vote) }()
	wg.Wait()
	if codes[0] != 201 || codes[1] != 201 {
		t.Fatalf("votes: %v", codes)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	found := false
	for i := 0; i < 3; i++ {
		var ev Event
		if e = conn.ReadJSON(&ev); e != nil {
			t.Fatal(e)
		}
		if ev.Kind == "match.found" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("WebSocket did not deliver match.found")
	}
	if code, _ := call("POST", path+"/votes", gt, vote); code != 409 {
		t.Fatalf("duplicate vote: %d", code)
	}
	status, matches := call("GET", path+"/", ht, "")
	if status != 200 || len(matches["matches"].([]any)) != 1 || int(matches["matches"].([]any)[0].(float64)) != 3 {
		t.Fatalf("matches: %d %v", status, matches)
	}
	if code, _ := call("POST", path+"/finish", gt, ""); code != 403 {
		t.Fatalf("guest finish: %d", code)
	}
	if code, _ := call("POST", path+"/finish", ht, ""); code != 200 {
		t.Fatalf("host finish: %d", code)
	}
	replayURL := strings.Replace(srv.URL, "http://", "ws://", 1) + path + "/ws?after=" + strconv.FormatInt(int64(matches["last_event_id"].(float64)), 10)
	replay, _, e := websocket.DefaultDialer.Dial(replayURL, headers)
	if e != nil {
		t.Fatal(e)
	}
	defer replay.Close()
	_ = replay.SetReadDeadline(time.Now().Add(3 * time.Second))
	var finished Event
	if e = replay.ReadJSON(&finished); e != nil || finished.Kind != "room.finished" {
		t.Fatalf("replay: %+v err=%v", finished, e)
	}
	if code, _ := call("POST", path+"/votes", ht, `{"movie_id":4,"choice":"like"}`); code != 409 {
		t.Fatalf("vote after finish: %d", code)
	}
	for i := 0; i < 5; i++ {
		if code, _ := call("POST", "/api/rooms/join", gt, `{"pin":"9999"}`); code != 404 {
			t.Fatalf("PIN attempt %d: %d", i, code)
		}
	}
	if code, _ := call("POST", "/api/rooms/join", gt, `{"pin":"9999"}`); code != 429 {
		t.Fatalf("PIN limit: %d", code)
	}
	status, retryRoom := call("POST", "/api/rooms", ht, `{"exclude_watched":false}`)
	if status != 201 {
		t.Fatalf("retry room: %d", status)
	}
	retryID := int64(retryRoom["id"].(float64))
	broken := httptest.NewServer(New(pool, unavailableCatalog{}, "abcdefghijklmnopqrstuvwxyz012345", nil).Router())
	defer broken.Close()
	req, e := http.NewRequest("POST", fmt.Sprintf("%s/api/rooms/%d/start", broken.URL, retryID), nil)
	if e != nil {
		t.Fatal(e)
	}
	req.Header.Set("Authorization", "Bearer "+ht)
	resp, e := http.DefaultClient.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 502 {
		t.Fatalf("catalog failure: %d", resp.StatusCode)
	}
	code, retryState := call("GET", fmt.Sprintf("/api/rooms/%d/", retryID), ht, "")
	if code != 200 || retryState["status"] != "lobby" {
		t.Fatalf("room changed after catalog failure: %d %v", code, retryState)
	}
}

type unavailableCatalog struct{}

func (unavailableCatalog) Discover(context.Context, catalog.Filters, int) ([]catalog.Movie, error) {
	return nil, errors.New("upstream unavailable")
}
