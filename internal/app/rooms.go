package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"example.com/movie-picker-backend/internal/catalog"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5"
)

type Event struct {
	ID        int64           `json:"id"`
	Kind      string          `json:"kind"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"created_at"`
}

func event(ctx context.Context, tx pgx.Tx, id int64, kind string, payload any) (Event, error) {
	raw, _ := json.Marshal(payload)
	var ev Event
	ev.Kind = kind
	ev.Payload = raw
	e := tx.QueryRow(ctx, "INSERT INTO room_events(room_id,kind,payload) VALUES($1,$2,$3) RETURNING id,created_at", id, kind, raw).Scan(&ev.ID, &ev.CreatedAt)
	return ev, e
}

type hub struct {
	mu      sync.Mutex
	clients map[int64]map[chan Event]struct{}
}

func newHub() *hub { return &hub{clients: map[int64]map[chan Event]struct{}{}} }
func (h *hub) subscribe(id int64) (chan Event, func()) {
	ch := make(chan Event, 64)
	h.mu.Lock()
	if h.clients[id] == nil {
		h.clients[id] = map[chan Event]struct{}{}
	}
	h.clients[id][ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.clients[id], ch)
		if len(h.clients[id]) == 0 {
			delete(h.clients, id)
		}
		h.mu.Unlock()
	}
}
func (h *hub) publish(id int64, e Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.clients[id] {
		select {
		case ch <- e:
		default:
			close(ch)
			delete(h.clients[id], ch)
		}
	}
}

type roomState struct {
	ID          int64            `json:"id"`
	HostID      int64            `json:"host_id"`
	Status      string           `json:"status"`
	Filters     catalog.Filters  `json:"filters"`
	Members     []int64          `json:"members"`
	Movies      []catalog.Movie  `json:"movies"`
	MyVotes     map[int64]string `json:"my_votes"`
	Matches     []int64          `json:"matches"`
	LastEventID int64            `json:"last_event_id"`
}

func (s *Server) getState(ctx context.Context, id, user int64) (roomState, error) {
	var out roomState
	tx, e := s.DB.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if e != nil {
		return out, e
	}
	defer tx.Rollback(ctx)
	rm, e := loadRoom(ctx, tx, id, false)
	if e != nil {
		return out, e
	}
	if !member(ctx, tx, id, user) {
		return out, errors.New("not member")
	}
	out.ID = id
	out.HostID = rm.HostID
	out.Status = rm.Status
	out.Filters = rm.Filters
	out.Members = []int64{}
	out.Movies = []catalog.Movie{}
	out.MyVotes = map[int64]string{}
	out.Matches = []int64{}
	rows, e := tx.Query(ctx, "SELECT user_id FROM room_members WHERE room_id=$1 ORDER BY joined_at,user_id", id)
	if e != nil {
		return out, e
	}
	for rows.Next() {
		var x int64
		_ = rows.Scan(&x)
		out.Members = append(out.Members, x)
	}
	rows.Close()
	rows, e = tx.Query(ctx, "SELECT movie_id,title,overview,poster_path,release_date,rating FROM room_movies WHERE room_id=$1 ORDER BY position", id)
	if e != nil {
		return out, e
	}
	for rows.Next() {
		var m catalog.Movie
		_ = rows.Scan(&m.ID, &m.Title, &m.Overview, &m.PosterPath, &m.ReleaseDate, &m.Rating)
		out.Movies = append(out.Movies, m)
	}
	rows.Close()
	rows, e = tx.Query(ctx, "SELECT movie_id,choice FROM votes WHERE room_id=$1 AND user_id=$2", id, user)
	if e != nil {
		return out, e
	}
	for rows.Next() {
		var mid int64
		var choice string
		_ = rows.Scan(&mid, &choice)
		out.MyVotes[mid] = choice
	}
	rows.Close()
	rows, e = tx.Query(ctx, "SELECT movie_id FROM matches WHERE room_id=$1 ORDER BY created_at,movie_id", id)
	if e != nil {
		return out, e
	}
	for rows.Next() {
		var x int64
		_ = rows.Scan(&x)
		out.Matches = append(out.Matches, x)
	}
	rows.Close()
	_ = tx.QueryRow(ctx, "SELECT COALESCE(MAX(id),0) FROM room_events WHERE room_id=$1", id).Scan(&out.LastEventID)
	return out, tx.Commit(ctx)
}
func (s *Server) state(w http.ResponseWriter, r *http.Request) {
	id, e := roomID(r)
	if e != nil {
		fail(w, 400, e.Error())
		return
	}
	st, e := s.getState(r.Context(), id, uid(r))
	if e != nil {
		if errors.Is(e, pgx.ErrNoRows) {
			fail(w, 404, "room not found")
		} else if e.Error() == "not member" {
			fail(w, 403, "not a member")
		} else {
			s.dbError(w, e)
		}
		return
	}
	respond(w, 200, st)
}
func (s *Server) roomMovies(w http.ResponseWriter, r *http.Request) {
	id, e := roomID(r)
	if e != nil {
		fail(w, 400, e.Error())
		return
	}
	st, e := s.getState(r.Context(), id, uid(r))
	if e != nil {
		fail(w, 403, "not a member")
		return
	}
	respond(w, 200, st.Movies)
}
func (s *Server) matches(w http.ResponseWriter, r *http.Request) {
	id, e := roomID(r)
	if e != nil {
		fail(w, 400, e.Error())
		return
	}
	st, e := s.getState(r.Context(), id, uid(r))
	if e != nil {
		fail(w, 403, "not a member")
		return
	}
	respond(w, 200, st.Matches)
}
func (s *Server) vote(w http.ResponseWriter, r *http.Request) {
	id, e := roomID(r)
	if e != nil {
		fail(w, 400, e.Error())
		return
	}
	var v struct {
		MovieID int64  `json:"movie_id"`
		Choice  string `json:"choice"`
	}
	if decode(r, &v) != nil || v.MovieID <= 0 || (v.Choice != "like" && v.Choice != "skip") {
		fail(w, 422, "invalid vote")
		return
	}
	tx, e := s.DB.Begin(r.Context())
	if e != nil {
		s.dbError(w, e)
		return
	}
	defer tx.Rollback(r.Context())
	rm, e := loadRoom(r.Context(), tx, id, true)
	if e != nil {
		fail(w, 404, "room not found")
		return
	}
	if !member(r.Context(), tx, id, uid(r)) {
		fail(w, 403, "not a member")
		return
	}
	if rm.Status != "active" {
		fail(w, 409, "room is not active")
		return
	}
	var exists bool
	_ = tx.QueryRow(r.Context(), "SELECT EXISTS(SELECT 1 FROM room_movies WHERE room_id=$1 AND movie_id=$2)", id, v.MovieID).Scan(&exists)
	if !exists {
		fail(w, 404, "movie not in room")
		return
	}
	tag, e := tx.Exec(r.Context(), "INSERT INTO votes(room_id,user_id,movie_id,choice) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING", id, uid(r), v.MovieID, v.Choice)
	if e != nil {
		s.dbError(w, e)
		return
	}
	if tag.RowsAffected() == 0 {
		fail(w, 409, "already voted")
		return
	}
	var likes, total int
	_ = tx.QueryRow(r.Context(), "SELECT count(*) FROM votes WHERE room_id=$1 AND movie_id=$2 AND choice='like'", id, v.MovieID).Scan(&likes)
	_ = tx.QueryRow(r.Context(), "SELECT count(*) FROM room_members WHERE room_id=$1", id).Scan(&total)
	progress, e := event(r.Context(), tx, id, "vote.progress", map[string]any{"movie_id": v.MovieID, "voted_by": uid(r), "votes_cast": likes + countSkips(r.Context(), tx, id, v.MovieID), "member_count": total})
	if e != nil {
		s.dbError(w, e)
		return
	}
	var matched *Event
	if likes == total {
		_, e = tx.Exec(r.Context(), "INSERT INTO matches(room_id,movie_id) VALUES($1,$2) ON CONFLICT DO NOTHING", id, v.MovieID)
		if e != nil {
			s.dbError(w, e)
			return
		}
		m, e := event(r.Context(), tx, id, "match.found", map[string]any{"movie_id": v.MovieID})
		if e != nil {
			s.dbError(w, e)
			return
		}
		matched = &m
	}
	if e = tx.Commit(r.Context()); e != nil {
		s.dbError(w, e)
		return
	}
	s.hub.publish(id, progress)
	if matched != nil {
		s.hub.publish(id, *matched)
	}
	respond(w, 201, map[string]any{"movie_id": v.MovieID, "choice": v.Choice, "match": matched != nil})
}
func countSkips(ctx context.Context, tx pgx.Tx, roomID, movieID int64) int {
	var n int
	_ = tx.QueryRow(ctx, "SELECT count(*) FROM votes WHERE room_id=$1 AND movie_id=$2 AND choice='skip'", roomID, movieID).Scan(&n)
	return n
}
func (s *Server) finish(w http.ResponseWriter, r *http.Request) {
	id, e := roomID(r)
	if e != nil {
		fail(w, 400, e.Error())
		return
	}
	tx, e := s.DB.Begin(r.Context())
	if e != nil {
		s.dbError(w, e)
		return
	}
	defer tx.Rollback(r.Context())
	rm, e := loadRoom(r.Context(), tx, id, true)
	if e != nil {
		fail(w, 404, "room not found")
		return
	}
	if rm.HostID != uid(r) {
		fail(w, 403, "host only")
		return
	}
	if rm.Status == "finished" {
		fail(w, 409, "already finished")
		return
	}
	_, e = tx.Exec(r.Context(), "UPDATE rooms SET status='finished',finished_at=now() WHERE id=$1", id)
	if e != nil {
		s.dbError(w, e)
		return
	}
	ev, e := event(r.Context(), tx, id, "room.finished", map[string]any{"room_id": id})
	if e != nil {
		s.dbError(w, e)
		return
	}
	if e = tx.Commit(r.Context()); e != nil {
		s.dbError(w, e)
		return
	}
	s.hub.publish(id, ev)
	respond(w, 200, map[string]string{"status": "finished"})
}
func (s *Server) readEvents(ctx context.Context, id, after int64) ([]Event, error) {
	rows, e := s.DB.Query(ctx, "SELECT id,kind,payload,created_at FROM room_events WHERE room_id=$1 AND id>$2 ORDER BY id LIMIT 500", id, after)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var ev Event
		if e = rows.Scan(&ev.ID, &ev.Kind, &ev.Payload, &ev.CreatedAt); e != nil {
			return nil, e
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	id, e := roomID(r)
	if e != nil {
		fail(w, 400, e.Error())
		return
	}
	if !s.isMember(r.Context(), id, uid(r)) {
		fail(w, 403, "not a member")
		return
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if after < 0 {
		after = 0
	}
	ev, e := s.readEvents(r.Context(), id, after)
	if e != nil {
		s.dbError(w, e)
		return
	}
	respond(w, 200, ev)
}
func (s *Server) isMember(ctx context.Context, id, user int64) bool {
	var ok bool
	_ = s.DB.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM room_members WHERE room_id=$1 AND user_id=$2)", id, user).Scan(&ok)
	return ok
}
func (s *Server) ws(w http.ResponseWriter, r *http.Request) {
	id, e := roomID(r)
	if e != nil {
		fail(w, 400, e.Error())
		return
	}
	if !s.isMember(r.Context(), id, uid(r)) {
		fail(w, 403, "not a member")
		return
	}
	up := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { origin := r.Header.Get("Origin"); return origin == "" || s.Origins[origin] }, ReadBufferSize: 1024, WriteBufferSize: 1024}
	conn, e := up.Upgrade(w, r, nil)
	if e != nil {
		return
	}
	defer conn.Close()
	ch, unsub := s.hub.subscribe(id)
	defer unsub()
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if after < 0 {
		after = 0
	}
	last := after
	for {
		ev, e := s.readEvents(r.Context(), id, last)
		if e != nil {
			return
		}
		for _, item := range ev {
			conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if conn.WriteJSON(item) != nil {
				return
			}
			last = item.ID
		}
		if len(ev) < 500 {
			break
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn.SetReadLimit(256)
		for {
			if _, _, e := conn.ReadMessage(); e != nil {
				return
			}
		}
	}()
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case item, ok := <-ch:
			if !ok {
				return
			}
			if item.ID <= last {
				continue
			}
			conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if conn.WriteJSON(item) != nil {
				return
			}
			last = item.ID
		case <-ticker.C:
			conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if conn.WriteMessage(websocket.PingMessage, nil) != nil {
				return
			}
		case <-done:
			return
		}
	}
}
