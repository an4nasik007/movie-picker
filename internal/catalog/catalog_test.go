package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMockFilters(t *testing.T) {
	got, e := (Mock{}).Discover(context.Background(), Filters{Genres: []int{878}, YearFrom: 2021, MinRating: 8}, 50)
	if e != nil {
		t.Fatal(e)
	}
	if len(got) != 1 || got[0].ID != 5 {
		t.Fatalf("unexpected filtered movies: %+v", got)
	}
}
func TestTMDBError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "rate limit", 429) }))
	defer srv.Close()
	_, e := (TMDB{Key: "test", BaseURL: srv.URL}).Discover(context.Background(), Filters{}, 50)
	if e == nil {
		t.Fatal("expected upstream error")
	}
}
func TestTMDBQuery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("with_genres") != "35|878" || q.Get("vote_average.gte") != "7.0" || q.Get("primary_release_date.gte") != "2020-01-01" {
			t.Errorf("unexpected query: %v", q)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"total_pages":1,"results":[{"id":42,"title":"Film","vote_average":8.2}]}`))
	}))
	defer srv.Close()
	ms, e := (TMDB{Key: "test", BaseURL: srv.URL}).Discover(context.Background(), Filters{Genres: []int{35, 878}, YearFrom: 2020, MinRating: 7}, 50)
	if e != nil || len(ms) != 1 || ms[0].ID != 42 {
		t.Fatalf("movies=%+v err=%v", ms, e)
	}
}
