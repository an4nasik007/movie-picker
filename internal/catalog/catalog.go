package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Filters struct {
	Genres         []int   `json:"genres"`
	YearFrom       int     `json:"year_from"`
	YearTo         int     `json:"year_to"`
	MinRating      float64 `json:"min_rating"`
	ExcludeWatched bool    `json:"exclude_watched"`
}

func (f Filters) Validate() error {
	if f.YearFrom < 0 || f.YearTo < 0 || (f.YearFrom > 0 && f.YearTo > 0 && f.YearFrom > f.YearTo) || f.YearTo > time.Now().Year()+3 || f.MinRating < 0 || f.MinRating > 10 || len(f.Genres) > 10 {
		return errors.New("invalid filters")
	}
	for _, g := range f.Genres {
		if g <= 0 {
			return errors.New("invalid genre")
		}
	}
	return nil
}

type Movie struct {
	ID          int64   `json:"id"`
	Title       string  `json:"title"`
	Overview    string  `json:"overview"`
	PosterPath  string  `json:"poster_path"`
	ReleaseDate string  `json:"release_date"`
	Rating      float64 `json:"rating"`
	GenreIDs    []int   `json:"genre_ids,omitempty"`
}
type Client interface {
	Discover(context.Context, Filters, int) ([]Movie, error)
}
type TMDB struct {
	Key, BaseURL string
	HTTP         *http.Client
}

func (t TMDB) Discover(ctx context.Context, f Filters, limit int) ([]Movie, error) {
	if t.Key == "" {
		return nil, errors.New("TMDB_API_KEY is empty")
	}
	if limit < 1 || limit > 100 {
		return nil, errors.New("invalid limit")
	}
	base := t.BaseURL
	if base == "" {
		base = "https://api.themoviedb.org/3"
	}
	client := t.HTTP
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	result := make([]Movie, 0, limit)
	seen := map[int64]bool{}
	for page := 1; page <= 5 && len(result) < limit; page++ {
		u, err := url.Parse(strings.TrimRight(base, "/") + "/discover/movie")
		if err != nil {
			return nil, err
		}
		q := u.Query()
		q.Set("api_key", t.Key)
		q.Set("language", "ru-RU")
		q.Set("include_adult", "false")
		q.Set("sort_by", "popularity.desc")
		q.Set("page", strconv.Itoa(page))
		if len(f.Genres) > 0 {
			parts := make([]string, len(f.Genres))
			for i, g := range f.Genres {
				parts[i] = strconv.Itoa(g)
			}
			q.Set("with_genres", strings.Join(parts, "|"))
		}
		if f.YearFrom > 0 {
			q.Set("primary_release_date.gte", fmt.Sprintf("%04d-01-01", f.YearFrom))
		}
		if f.YearTo > 0 {
			q.Set("primary_release_date.lte", fmt.Sprintf("%04d-12-31", f.YearTo))
		}
		if f.MinRating > 0 {
			q.Set("vote_average.gte", strconv.FormatFloat(f.MinRating, 'f', 1, 64))
		}
		u.RawQuery = q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("tmdb request: %w", err)
		}
		var body struct {
			Results []struct {
				ID          int64   `json:"id"`
				Title       string  `json:"title"`
				Overview    string  `json:"overview"`
				PosterPath  string  `json:"poster_path"`
				ReleaseDate string  `json:"release_date"`
				Rating      float64 `json:"vote_average"`
				GenreIDs    []int   `json:"genre_ids"`
			} `json:"results"`
			TotalPages int `json:"total_pages"`
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			return nil, fmt.Errorf("tmdb status %d", resp.StatusCode)
		}
		err = json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 2<<20)).Decode(&body)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("tmdb decode: %w", err)
		}
		for _, m := range body.Results {
			if m.ID <= 0 || m.Title == "" || seen[m.ID] {
				continue
			}
			seen[m.ID] = true
			result = append(result, Movie{m.ID, m.Title, m.Overview, m.PosterPath, m.ReleaseDate, m.Rating, m.GenreIDs})
			if len(result) >= limit {
				break
			}
		}
		if page >= body.TotalPages {
			break
		}
	}
	return result, nil
}

type Mock struct{}

var Sample = []Movie{
	{1, "Космическое путешествие", "Экспедиция к далёкой планете", "/one.jpg", "2020-05-01", 8.1, []int{12, 878}},
	{2, "Тёплый вечер", "История дружбы", "/two.jpg", "2019-02-02", 7.3, []int{35, 18}},
	{3, "Тайна маяка", "Приключение у моря", "/three.jpg", "2022-11-03", 7.9, []int{12, 9648}},
	{4, "Зимний город", "Семейная история", "/four.jpg", "2021-12-05", 6.8, []int{18}},
	{5, "Большая комета", "Научная фантастика", "/five.jpg", "2024-03-07", 8.4, []int{878}},
}

func (Mock) Discover(_ context.Context, f Filters, limit int) ([]Movie, error) {
	if err := f.Validate(); err != nil {
		return nil, err
	}
	out := []Movie{}
	for _, m := range Sample {
		year, _ := strconv.Atoi(m.ReleaseDate[:4])
		if f.YearFrom > 0 && year < f.YearFrom || f.YearTo > 0 && year > f.YearTo || m.Rating < f.MinRating {
			continue
		}
		if len(f.Genres) > 0 {
			ok := false
			for _, g := range f.Genres {
				for _, mg := range m.GenreIDs {
					if g == mg {
						ok = true
					}
				}
			}
			if !ok {
				continue
			}
		}
		out = append(out, m)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}
