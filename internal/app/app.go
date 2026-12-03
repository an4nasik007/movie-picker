package app

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"example.com/movie-picker-backend/internal/catalog"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

type Server struct {
	DB      *pgxpool.Pool
	Catalog catalog.Client
	Secret  []byte
	Origins map[string]bool
	hub     *hub
}

func New(db *pgxpool.Pool, c catalog.Client, secret string, origins []string) *Server {
	o := map[string]bool{}
	for _, s := range origins {
		o[strings.TrimSpace(s)] = true
	}
	return &Server{DB: db, Catalog: c, Secret: []byte(secret), Origins: o, hub: newHub()}
}

type ctxKey int

const userKey ctxKey = 1

func uid(r *http.Request) int64 { v, _ := r.Context().Value(userKey).(int64); return v }
func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, status int, msg string) {
	respond(w, status, map[string]string{"error": msg})
}
func decode(r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(nil, r.Body, 64<<10)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		if err == nil {
			return errors.New("trailing JSON")
		}
		return err
	}
	return nil
}
func roomID(r *http.Request) (int64, error) {
	id, e := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if e != nil || id <= 0 {
		return 0, errors.New("invalid room id")
	}
	return id, nil
}
func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Recoverer, middleware.RequestID, middleware.Timeout(30*time.Second))
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if s.DB.Ping(ctx) != nil {
			fail(w, 503, "database unavailable")
			return
		}
		respond(w, 200, map[string]string{"status": "ok"})
	})
	r.Route("/api", func(r chi.Router) {
		r.Post("/auth/register", s.register)
		r.Post("/auth/login", s.login)
		r.Group(func(r chi.Router) {
			r.Use(s.auth)
			r.Get("/movies", s.movies)
			r.Get("/history", s.history)
			r.Post("/history", s.addHistory)
			r.Delete("/history/{movieID}", s.deleteHistory)
			r.Post("/rooms", s.createRoom)
			r.Post("/rooms/join", s.joinPIN)
			r.Post("/rooms/join-link", s.joinLink)
			r.Route("/rooms/{id}", func(r chi.Router) {
				r.Get("/", s.state)
				r.Patch("/filters", s.filters)
				r.Post("/start", s.start)
				r.Get("/movies", s.roomMovies)
				r.Post("/votes", s.vote)
				r.Get("/matches", s.matches)
				r.Post("/finish", s.finish)
				r.Get("/events", s.events)
				r.Get("/ws", s.ws)
			})
		})
	})
	return r
}

func (s *Server) token(id int64) string {
	head := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	p, _ := json.Marshal(map[string]any{"sub": strconv.FormatInt(id, 10), "exp": time.Now().Add(24 * time.Hour).Unix()})
	body := base64.RawURLEncoding.EncodeToString(p)
	msg := head + "." + body
	h := hmac.New(sha256.New, s.Secret)
	h.Write([]byte(msg))
	return msg + "." + base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}
func (s *Server) verify(tok string) (int64, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return 0, errors.New("token format")
	}
	h := hmac.New(sha256.New, s.Secret)
	h.Write([]byte(parts[0] + "." + parts[1]))
	sig, e := base64.RawURLEncoding.DecodeString(parts[2])
	if e != nil || !hmac.Equal(sig, h.Sum(nil)) {
		return 0, errors.New("token signature")
	}
	payload, e := base64.RawURLEncoding.DecodeString(parts[1])
	if e != nil {
		return 0, e
	}
	var v struct {
		Sub string `json:"sub"`
		Exp int64  `json:"exp"`
	}
	if json.Unmarshal(payload, &v) != nil || v.Exp <= time.Now().Unix() {
		return 0, errors.New("token expired")
	}
	id, e := strconv.ParseInt(v.Sub, 10, 64)
	if e != nil || id <= 0 {
		return 0, errors.New("token subject")
	}
	return id, nil
}
func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if tok == r.Header.Get("Authorization") && strings.HasSuffix(r.URL.Path, "/ws") {
			tok = r.URL.Query().Get("token")
		}
		id, e := s.verify(tok)
		if e != nil {
			fail(w, 401, "unauthorized")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey, id)))
	})
}
func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	var v struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if decode(r, &v) != nil {
		fail(w, 400, "invalid JSON")
		return
	}
	v.Email = strings.ToLower(strings.TrimSpace(v.Email))
	if len(v.Email) > 254 || !strings.Contains(v.Email, "@") || len(v.Password) < 8 || len(v.Password) > 72 {
		fail(w, 422, "invalid email or password (8-72 chars)")
		return
	}
	hash, e := bcrypt.GenerateFromPassword([]byte(v.Password), bcrypt.DefaultCost)
	if e != nil {
		fail(w, 500, "password hash failed")
		return
	}
	var id int64
	e = s.DB.QueryRow(r.Context(), "INSERT INTO users(email,password_hash) VALUES($1,$2) RETURNING id", v.Email, string(hash)).Scan(&id)
	if e != nil {
		if strings.Contains(e.Error(), "users_email_key") {
			fail(w, 409, "email already registered")
			return
		}
		s.dbError(w, e)
		return
	}
	respond(w, 201, map[string]any{"user_id": id, "access_token": s.token(id), "token_type": "Bearer"})
}
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var v struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if decode(r, &v) != nil {
		fail(w, 400, "invalid JSON")
		return
	}
	var id int64
	var hash string
	e := s.DB.QueryRow(r.Context(), "SELECT id,password_hash FROM users WHERE email=$1", strings.ToLower(strings.TrimSpace(v.Email))).Scan(&id, &hash)
	if e != nil || bcrypt.CompareHashAndPassword([]byte(hash), []byte(v.Password)) != nil {
		fail(w, 401, "invalid credentials")
		return
	}
	respond(w, 200, map[string]any{"user_id": id, "access_token": s.token(id), "token_type": "Bearer"})
}
func (s *Server) dbError(w http.ResponseWriter, e error) {
	slog.Error("database operation failed", "error", e)
	fail(w, 500, "database error")
}
func (s *Server) movies(w http.ResponseWriter, r *http.Request) {
	var f catalog.Filters
	if raw := r.URL.Query().Get("filters"); raw != "" {
		if e := json.Unmarshal([]byte(raw), &f); e != nil {
			fail(w, 400, "invalid filters JSON")
			return
		}
	}
	if e := f.Validate(); e != nil {
		fail(w, 422, e.Error())
		return
	}
	ms, e := s.Catalog.Discover(r.Context(), f, 50)
	if e != nil {
		fail(w, 502, "catalog unavailable")
		return
	}
	respond(w, 200, ms)
}
func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	rows, e := s.DB.Query(r.Context(), "SELECT movie_id FROM watch_history WHERE user_id=$1 ORDER BY created_at DESC", uid(r))
	if e != nil {
		s.dbError(w, e)
		return
	}
	defer rows.Close()
	ids := []int64{}
	for rows.Next() {
		var id int64
		if rows.Scan(&id) != nil {
			s.dbError(w, rows.Err())
			return
		}
		ids = append(ids, id)
	}
	respond(w, 200, map[string]any{"movie_ids": ids})
}
func (s *Server) addHistory(w http.ResponseWriter, r *http.Request) {
	var v struct {
		MovieID int64 `json:"movie_id"`
	}
	if decode(r, &v) != nil || v.MovieID <= 0 {
		fail(w, 422, "invalid movie_id")
		return
	}
	_, e := s.DB.Exec(r.Context(), "INSERT INTO watch_history(user_id,movie_id) VALUES($1,$2) ON CONFLICT DO NOTHING", uid(r), v.MovieID)
	if e != nil {
		s.dbError(w, e)
		return
	}
	w.WriteHeader(204)
}
func (s *Server) deleteHistory(w http.ResponseWriter, r *http.Request) {
	id, e := strconv.ParseInt(chi.URLParam(r, "movieID"), 10, 64)
	if e != nil || id <= 0 {
		fail(w, 400, "invalid movie id")
		return
	}
	_, e = s.DB.Exec(r.Context(), "DELETE FROM watch_history WHERE user_id=$1 AND movie_id=$2", uid(r), id)
	if e != nil {
		s.dbError(w, e)
		return
	}
	w.WriteHeader(204)
}
func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, e := rand.Read(b); e != nil {
		return "", e
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
func randomPIN() (string, error) {
	b := make([]byte, 2)
	if _, e := rand.Read(b); e != nil {
		return "", e
	}
	return fmt.Sprintf("%04d", ((int(b[0])<<8)|int(b[1]))%10000), nil
}

type room struct {
	ID, HostID          int64
	Status, Pin, Invite string
	Filters             catalog.Filters
}

func loadRoom(ctx context.Context, tx pgx.Tx, id int64, lock bool) (room, error) {
	q := "SELECT id,host_id,status,pin,invite_token,filters FROM rooms WHERE id=$1"
	if lock {
		q += " FOR UPDATE"
	}
	var v room
	var raw []byte
	e := tx.QueryRow(ctx, q, id).Scan(&v.ID, &v.HostID, &v.Status, &v.Pin, &v.Invite, &raw)
	if e == nil {
		e = json.Unmarshal(raw, &v.Filters)
	}
	return v, e
}
func member(ctx context.Context, tx pgx.Tx, id, user int64) bool {
	var ok bool
	_ = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM room_members WHERE room_id=$1 AND user_id=$2)", id, user).Scan(&ok)
	return ok
}
func (s *Server) createRoom(w http.ResponseWriter, r *http.Request) {
	var f catalog.Filters
	if decode(r, &f) != nil || f.Validate() != nil {
		fail(w, 422, "invalid filters")
		return
	}
	raw, _ := json.Marshal(f)
	token, e := randomToken(24)
	if e != nil {
		fail(w, 500, "random source failed")
		return
	}
	for i := 0; i < 10; i++ {
		pin, e := randomPIN()
		if e != nil {
			fail(w, 500, "random source failed")
			return
		}
		tx, e := s.DB.Begin(r.Context())
		if e != nil {
			s.dbError(w, e)
			return
		}
		var id int64
		e = tx.QueryRow(r.Context(), "INSERT INTO rooms(host_id,pin,invite_token,filters) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING RETURNING id", uid(r), pin, token, raw).Scan(&id)
		if e == nil {
			_, e = tx.Exec(r.Context(), "INSERT INTO room_members(room_id,user_id) VALUES($1,$2)", id, uid(r))
		}
		if e == nil {
			e = tx.Commit(r.Context())
		} else {
			_ = tx.Rollback(r.Context())
		}
		if e == nil {
			respond(w, 201, map[string]any{"id": id, "pin": pin, "invite_token": token, "status": "lobby"})
			return
		}
		_ = tx.Rollback(r.Context())
		if !errors.Is(e, pgx.ErrNoRows) {
			s.dbError(w, e)
			return
		}
	}
	fail(w, 503, "no available PIN")
}
func (s *Server) joinPIN(w http.ResponseWriter, r *http.Request) {
	var v struct {
		PIN string `json:"pin"`
	}
	if decode(r, &v) != nil || len(v.PIN) != 4 || v.PIN[0] < '0' || v.PIN[0] > '9' || v.PIN[1] < '0' || v.PIN[1] > '9' || v.PIN[2] < '0' || v.PIN[2] > '9' || v.PIN[3] < '0' || v.PIN[3] > '9' {
		fail(w, 422, "invalid PIN")
		return
	}
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	tx, e := s.DB.Begin(r.Context())
	if e != nil {
		s.dbError(w, e)
		return
	}
	defer tx.Rollback(r.Context())
	var attempts int
	e = tx.QueryRow(r.Context(), "INSERT INTO pin_attempts(actor_id,ip,window_start,failures) VALUES($1,$2,now(),1) ON CONFLICT(actor_id,ip) DO UPDATE SET failures=CASE WHEN pin_attempts.window_start<now()-interval '15 minutes' THEN 1 ELSE pin_attempts.failures+1 END, window_start=CASE WHEN pin_attempts.window_start<now()-interval '15 minutes' THEN now() ELSE pin_attempts.window_start END RETURNING failures", uid(r), ip).Scan(&attempts)
	if e != nil {
		s.dbError(w, e)
		return
	}
	if attempts > 5 {
		_ = tx.Commit(r.Context())
		fail(w, 429, "too many PIN attempts")
		return
	}
	var id int64
	e = tx.QueryRow(r.Context(), "SELECT id FROM rooms WHERE pin=$1 AND status='lobby' FOR UPDATE", v.PIN).Scan(&id)
	if e != nil {
		_ = tx.Commit(r.Context())
		fail(w, 404, "room not found")
		return
	}
	tag, e := tx.Exec(r.Context(), "INSERT INTO room_members(room_id,user_id) VALUES($1,$2) ON CONFLICT DO NOTHING", id, uid(r))
	if e != nil {
		s.dbError(w, e)
		return
	}
	var ev Event
	if tag.RowsAffected() > 0 {
		ev, e = event(r.Context(), tx, id, "member.joined", map[string]any{"user_id": uid(r)})
		if e != nil {
			s.dbError(w, e)
			return
		}
	}
	if e = tx.Commit(r.Context()); e != nil {
		s.dbError(w, e)
		return
	}
	if ev.ID > 0 {
		s.hub.publish(id, ev)
	}
	respond(w, 200, map[string]int64{"room_id": id})
}
func (s *Server) joinLink(w http.ResponseWriter, r *http.Request) {
	var v struct {
		InviteToken string `json:"invite_token"`
	}
	if decode(r, &v) != nil || len(v.InviteToken) < 20 {
		fail(w, 422, "invalid token")
		return
	}
	tx, e := s.DB.Begin(r.Context())
	if e != nil {
		s.dbError(w, e)
		return
	}
	defer tx.Rollback(r.Context())
	var id int64
	e = tx.QueryRow(r.Context(), "SELECT id FROM rooms WHERE invite_token=$1 AND status='lobby' FOR UPDATE", v.InviteToken).Scan(&id)
	if e != nil {
		fail(w, 404, "room not found")
		return
	}
	tag, e := tx.Exec(r.Context(), "INSERT INTO room_members(room_id,user_id) VALUES($1,$2) ON CONFLICT DO NOTHING", id, uid(r))
	if e != nil {
		s.dbError(w, e)
		return
	}
	var ev Event
	if tag.RowsAffected() > 0 {
		ev, e = event(r.Context(), tx, id, "member.joined", map[string]any{"user_id": uid(r)})
		if e != nil {
			s.dbError(w, e)
			return
		}
	}
	if e = tx.Commit(r.Context()); e != nil {
		s.dbError(w, e)
		return
	}
	if ev.ID > 0 {
		s.hub.publish(id, ev)
	}
	respond(w, 200, map[string]int64{"room_id": id})
}
func (s *Server) filters(w http.ResponseWriter, r *http.Request) {
	id, e := roomID(r)
	if e != nil {
		fail(w, 400, e.Error())
		return
	}
	var f catalog.Filters
	if decode(r, &f) != nil || f.Validate() != nil {
		fail(w, 422, "invalid filters")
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
	if rm.Status != "lobby" {
		fail(w, 409, "room already started")
		return
	}
	raw, _ := json.Marshal(f)
	_, e = tx.Exec(r.Context(), "UPDATE rooms SET filters=$1 WHERE id=$2", raw, id)
	if e != nil {
		s.dbError(w, e)
		return
	}
	ev, e := event(r.Context(), tx, id, "room.filters", f)
	if e != nil {
		s.dbError(w, e)
		return
	}
	if e = tx.Commit(r.Context()); e != nil {
		s.dbError(w, e)
		return
	}
	s.hub.publish(id, ev)
	respond(w, 200, f)
}
func (s *Server) start(w http.ResponseWriter, r *http.Request) {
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
	rm, e := loadRoom(r.Context(), tx, id, false)
	_ = tx.Rollback(r.Context())
	if e != nil {
		fail(w, 404, "room not found")
		return
	}
	if rm.HostID != uid(r) {
		fail(w, 403, "host only")
		return
	}
	if rm.Status != "lobby" {
		fail(w, 409, "room already started")
		return
	}
	movies, e := s.Catalog.Discover(r.Context(), rm.Filters, 100)
	if e != nil {
		fail(w, 502, "catalog unavailable; room remains open")
		return
	}
	tx, e = s.DB.Begin(r.Context())
	if e != nil {
		s.dbError(w, e)
		return
	}
	defer tx.Rollback(r.Context())
	originalFilters, _ := json.Marshal(rm.Filters)
	rm, e = loadRoom(r.Context(), tx, id, true)
	currentFilters, _ := json.Marshal(rm.Filters)
	if e != nil || rm.Status != "lobby" || string(originalFilters) != string(currentFilters) {
		fail(w, 409, "room changed")
		return
	}
	if rm.HostID != uid(r) {
		fail(w, 403, "host only")
		return
	}
	if rm.Filters.Validate() != nil {
		fail(w, 422, "invalid filters")
		return
	}
	watched := map[int64]bool{}
	if rm.Filters.ExcludeWatched {
		rows, e := tx.Query(r.Context(), "SELECT DISTINCT movie_id FROM watch_history WHERE user_id IN (SELECT user_id FROM room_members WHERE room_id=$1)", id)
		if e != nil {
			s.dbError(w, e)
			return
		}
		for rows.Next() {
			var mid int64
			_ = rows.Scan(&mid)
			watched[mid] = true
		}
		rows.Close()
	}
	n := 0
	for _, m := range movies {
		if watched[m.ID] {
			continue
		}
		if n == 50 {
			break
		}
		n++
		_, e = tx.Exec(r.Context(), "INSERT INTO room_movies(room_id,movie_id,position,title,overview,poster_path,release_date,rating) VALUES($1,$2,$3,$4,$5,$6,$7,$8)", id, m.ID, n, m.Title, m.Overview, m.PosterPath, m.ReleaseDate, m.Rating)
		if e != nil {
			s.dbError(w, e)
			return
		}
	}
	if n == 0 {
		fail(w, 422, "no movies; adjust filters or watch history")
		return
	}
	_, e = tx.Exec(r.Context(), "UPDATE rooms SET status='active',started_at=now() WHERE id=$1", id)
	if e != nil {
		s.dbError(w, e)
		return
	}
	ev, e := event(r.Context(), tx, id, "room.started", map[string]any{"movie_count": n})
	if e != nil {
		s.dbError(w, e)
		return
	}
	if e = tx.Commit(r.Context()); e != nil {
		s.dbError(w, e)
		return
	}
	s.hub.publish(id, ev)
	respond(w, 200, map[string]any{"status": "active", "movie_count": n})
}
