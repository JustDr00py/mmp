package output

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/JustDr00py/mmp/internal/db"
	"github.com/JustDr00py/mmp/internal/source/xtream"
)

// fakeVOD: categories 1 Action and 2 Kids (movies), 5 Drama (series).
// Alice (user 1) is granted Action and Drama; admins see everything.
type fakeVOD struct {
	infoCalls int
	panelURL  string
	maxConns  int32
	pooled    bool // movie 101 also on provider 2
	// copies101, when set, are movie 101's copies (another panel's
	// copies included), returned as given.
	copies101 []db.ListUserVODItemCopiesRow
	tmdb      map[string]string  // cached TMDB details by "kind/id"
	episodes  []db.SeriesEpisode // when set, every series' episodes
}

func f32(v float32) *float32 { return &v }
func tp(u int64) *time.Time  { t := time.Unix(u, 0); return &t }

func granted(userID int64, admin bool, cat int64) bool {
	return admin || (userID == 1 && (cat == 1 || cat == 5))
}

func (f *fakeVOD) ListUserVODCategories(_ context.Context, a db.ListUserVODCategoriesParams) ([]db.ListUserVODCategoriesRow, error) {
	all := []db.ListUserVODCategoriesRow{{ID: 1, Kind: "movie", Name: "Action"}, {ID: 2, Kind: "movie", Name: "Kids & <Family>"}, {ID: 5, Kind: "series", Name: "Drama"}}
	var out []db.ListUserVODCategoriesRow
	for _, c := range all {
		if c.Kind == a.Kind && granted(a.UserID, a.IsAdmin, c.ID) {
			out = append(out, c)
		}
	}
	return out, nil
}

var movies = []db.ListUserVODItemsRow{
	{ID: 101, Name: "Die Hard", Icon: "http://img.example/dh.jpg", Rating: f32(7.5), ContainerExtension: "mkv", TmdbID: "562", AddedAt: tp(1700000000), CategoryID: 1,
		Title: "Die Hard", Year: 1988},
	{ID: 102, Name: "Cars", ContainerExtension: "mp4", CategoryID: 2},
}

func (f *fakeVOD) ListUserVODItems(_ context.Context, a db.ListUserVODItemsParams) ([]db.ListUserVODItemsRow, error) {
	var out []db.ListUserVODItemsRow
	for _, m := range movies {
		if granted(a.UserID, a.IsAdmin, m.CategoryID) && (a.CategoryID == nil || *a.CategoryID == m.CategoryID) {
			out = append(out, m)
		}
	}
	return out, nil
}

var show = db.ListUserSeriesRow{ID: 7, Name: "The Show", Cover: "http://img.example/show.jpg", Plot: "A plot.", Cast: "A, B",
	Director: "D", Genre: "Drama", ReleaseDate: "2020-01-01", Rating: f32(8), LastModified: tp(1700000500), CategoryID: 5}

func (f *fakeVOD) ListUserVODGrants(_ context.Context, userID int64) ([]int64, error) {
	if userID == 1 {
		return []int64{1, 5}, nil
	}
	return nil, nil
}

func (f *fakeVOD) ListUserSeries(_ context.Context, a db.ListUserSeriesParams) ([]db.ListUserSeriesRow, error) {
	if !granted(a.UserID, a.IsAdmin, show.CategoryID) || (a.CategoryID != nil && *a.CategoryID != 5) {
		return nil, nil
	}
	return []db.ListUserSeriesRow{show}, nil
}

// ListUserVODItemCopies: every movie is on provider 1; with f.pooled,
// movie 101 also has a copy on provider 2 (a pooled account).
func (f *fakeVOD) ListUserVODItemCopies(_ context.Context, a db.ListUserVODItemCopiesParams) ([]db.ListUserVODItemCopiesRow, error) {
	for _, m := range movies {
		if m.ID == a.ID && granted(a.UserID, a.IsAdmin, m.CategoryID) {
			row := db.ListUserVODItemCopiesRow{ID: m.ID, ProviderID: 1, ExternalID: strconv.FormatInt(m.ID-90, 10), Name: m.Name, ContainerExtension: m.ContainerExtension, Icon: m.Icon,
				Rating: m.Rating, TmdbID: m.TmdbID, AddedAt: m.AddedAt, CategoryID: m.CategoryID,
				Title: m.Title, Year: m.Year, Quality: m.Quality}
			if m.ID == 101 && f.copies101 != nil {
				return f.copies101, nil
			}
			out := []db.ListUserVODItemCopiesRow{row}
			if f.pooled && m.ID == 101 {
				row.ID, row.ProviderID = 9101, 2
				out = append(out, row)
			}
			return out, nil
		}
	}
	return nil, nil
}

func (f *fakeVOD) ListUserSeriesCopies(_ context.Context, a db.ListUserSeriesCopiesParams) ([]db.ListUserSeriesCopiesRow, error) {
	if a.ID == 8 && !a.IsAdmin { // series 8 sits in category 6, granted to nobody
		return nil, nil
	}
	if a.ID != show.ID || !granted(a.UserID, a.IsAdmin, show.CategoryID) {
		return nil, nil
	}
	return []db.ListUserSeriesCopiesRow{{ID: show.ID, Name: show.Name, Cover: show.Cover, Plot: show.Plot, Cast: show.Cast, Director: show.Director,
		Genre: show.Genre, ReleaseDate: show.ReleaseDate, Rating: show.Rating, LastModified: show.LastModified, CategoryID: show.CategoryID}}, nil
}

func (f *fakeVOD) ListUserEpisodeCopies(_ context.Context, a db.ListUserEpisodeCopiesParams) ([]db.ListUserEpisodeCopiesRow, error) {
	if a.ID == 701 && granted(a.UserID, a.IsAdmin, 5) {
		return []db.ListUserEpisodeCopiesRow{{ID: 701, ExternalID: "7001", ContainerExtension: "mkv", SeriesID: 7, ProviderID: 1,
			SeriesName: "Show", Season: 1, EpisodeNum: 2}}, nil
	}
	return nil, nil
}

// GetProvider is the panel behind every item: f.panelURL (set by playback
// tests), allowing f.maxConns connections.
func (f *fakeVOD) GetProvider(_ context.Context, id int64) (db.Provider, error) {
	return db.Provider{ID: id, Type: "xtream", Url: f.panelURL, Username: "puser", Password: "ppass", MaxConnections: f.maxConns, Enabled: true}, nil
}

// GetTMDBCache serves tmdb, keyed by "kind/id".
func (f *fakeVOD) GetTMDBCache(_ context.Context, a db.GetTMDBCacheParams) (db.TmdbCache, error) {
	if raw, ok := f.tmdb[a.Kind+"/"+a.TmdbID]; ok {
		return db.TmdbCache{Kind: a.Kind, TmdbID: a.TmdbID, Data: []byte(raw)}, nil
	}
	return db.TmdbCache{}, pgx.ErrNoRows
}

// MovieInfo is a panel info block, including a provider playback URL that
// must never reach a customer.
func (f *fakeVOD) MovieInfo(_ context.Context, id int64) (json.RawMessage, error) {
	f.infoCalls++
	return json.RawMessage(`{"tmdb_id":"562","plot":"An officer...","genre":"Action","duration_secs":7920,"duration":"02:12:00",
		"backdrop_path":["http://img.example/bd.jpg"],"direct_source":"http://prov.example/movie/u/p/11.mkv",
		"trailer_stream":"http://prov.example:8080/movie/user/pass/11.mkv","name":"Panel Name"}`), nil
}

func (f *fakeVOD) SeriesEpisodes(_ context.Context, id int64) (db.Series, []db.SeriesEpisode, error) {
	if f.episodes != nil {
		return db.Series{ID: id}, f.episodes, nil
	}
	return db.Series{ID: id, Info: json.RawMessage(`{"plot":"Panel plot","youtube_trailer":"abc","episode_run_time":"45"}`)},
		[]db.SeriesEpisode{
			{ID: 701, SeriesID: id, Season: 1, EpisodeNum: 1, Title: "Pilot", ContainerExtension: "mkv", DurationSecs: 2700, Plot: "First.", AddedAt: tp(1700000100)},
			{ID: 702, SeriesID: id, Season: 1, EpisodeNum: 2, Title: "Second", ContainerExtension: "mkv", DurationSecs: 2650},
			{ID: 801, SeriesID: id, Season: 2, EpisodeNum: 1, Title: "Return", ContainerExtension: "mp4", DurationSecs: 3000, Image: "http://img.example/s2e1.jpg"},
		}, nil
}

func newVODHandlers(t *testing.T) (http.Handler, *fakeVOD) {
	t.Helper()
	hs, _ := newTestHandlers(t)
	f := &fakeVOD{}
	hs.VOD = f
	return chiRouter(hs), f
}

func TestPlayerAPIVODGolden(t *testing.T) {
	h, _ := newVODHandlers(t)
	const alice = "/player_api.php?username=alice&password=alice-pw1"
	const root = "/player_api.php?username=root&password=root-pw1"
	for _, tc := range []struct{ name, path string }{
		{"vod_categories_customer", alice + "&action=get_vod_categories"},
		{"vod_categories_admin", root + "&action=get_vod_categories"},
		{"vod_streams_customer", alice + "&action=get_vod_streams"},
		{"vod_streams_category", root + "&action=get_vod_streams&category_id=2"},
		{"vod_streams_bad_category", root + "&action=get_vod_streams&category_id=abc"},
		{"vod_info", alice + "&action=get_vod_info&vod_id=101"},
		{"vod_info_forbidden", alice + "&action=get_vod_info&vod_id=102"},
		{"series_categories", alice + "&action=get_series_categories"},
		{"series_list", alice + "&action=get_series"},
		{"series_info", alice + "&action=get_series_info&series_id=7"},
		{"series_info_forbidden", alice + "&action=get_series_info&series_id=8"},
		{"series_info_unknown", alice + "&action=get_series_info&series_id=999"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, _, body := get(t, h, tc.path)
			if code != 200 {
				t.Fatalf("%s = %d %s", tc.path, code, body)
			}
			golden(t, tc.name, body)
		})
	}
}

func TestVODInfoNeverLeaksProviderURLs(t *testing.T) {
	h, _ := newVODHandlers(t)
	_, _, body := get(t, h, "/player_api.php?username=alice&password=alice-pw1&action=get_vod_info&vod_id=101")
	if strings.Contains(body, "prov.example") || !strings.Contains(body, `"direct_source":""`) {
		t.Errorf("provider URL leaked or direct_source set:\n%s", body)
	}
	if !strings.Contains(body, `"name":"Die Hard"`) || strings.Contains(body, "Panel Name") || !strings.Contains(body, "img.example/bd.jpg") {
		t.Errorf("MMP's name must win and images stay:\n%s", body)
	}
}

// TestVODDecodesAsPanel: the repo's Xtream ingest client (written against
// real panels) reads MMP's movie and series answers.
func TestVODDecodesAsPanel(t *testing.T) {
	h, _ := newVODHandlers(t)
	srv := httptest.NewServer(h)
	defer srv.Close()
	c, err := xtream.New(srv.URL, "root", "root-pw1", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	cats, err := c.VODCategories(ctx)
	if err != nil || len(cats) != 2 || cats[1].CategoryName != "Kids & <Family>" {
		t.Fatalf("categories = %+v %v", cats, err)
	}
	ms, err := c.VODStreams(ctx)
	if err != nil || len(ms) != 2 || ms[0].StreamID.Int() != 101 || ms[0].ContainerExtension != "mkv" {
		t.Fatalf("movies = %+v %v", ms, err)
	}
	if x, ok := ms[0].Rating.Float(); !ok || x != 7.5 {
		t.Errorf("rating = %v", ms[0].Rating)
	}
	shows, err := c.Series(ctx)
	if err != nil || len(shows) != 1 || shows[0].SeriesID.Int() != 7 || shows[0].Released() != "2020-01-01" {
		t.Fatalf("series = %+v %v", shows, err)
	}
	info, err := c.SeriesInfo(ctx, "7")
	if err != nil || len(info.Episodes) != 3 {
		t.Fatalf("series info = %+v %v", info, err)
	}
	for _, e := range info.Episodes {
		if e.ID == "801" && (e.Season.Int() != 2 || e.ContainerExtension != "mp4" || e.Details().DurationSecs.Int() != 3000) {
			t.Errorf("episode 801 = %+v", e)
		}
	}
	if vi, err := c.VODInfo(ctx, "101"); err != nil || !strings.Contains(string(vi), `"tmdb_id":"562"`) {
		t.Errorf("vod info = %s %v", vi, err)
	}
}

func (f *fakeVOD) ListUserCachedEpisodes(_ context.Context, a db.ListUserCachedEpisodesParams) ([]db.ListUserCachedEpisodesRow, error) {
	if !granted(a.UserID, a.IsAdmin, 5) {
		return nil, nil
	}
	return []db.ListUserCachedEpisodesRow{
		{ID: 701, Season: 1, EpisodeNum: 1, Title: "Pilot", ContainerExtension: "mkv", SeriesID: 7, SeriesName: "The Show", Cover: "http://img.example/show.jpg"},
		{ID: 702, Season: 1, EpisodeNum: 2, Title: "Evil\n#EXTINF:-1,Injected", ContainerExtension: "mkv", SeriesID: 7, SeriesName: "The Show"},
	}, nil
}

func TestPlaylistVODEntries(t *testing.T) {
	h, _ := newVODHandlers(t)
	const q = "/get.php?username=alice&password=alice-pw1&type=m3u_plus"

	_, _, plain := get(t, h, q)
	if strings.Contains(plain, "/movie/") || strings.Contains(plain, "/series/") {
		t.Errorf("VOD entries without the flag:\n%s", plain)
	}

	_, _, withVOD := get(t, h, q+"&vod=1")
	wantMovie := `#EXTINF:-1 tvg-name="Die Hard" tvg-logo="http://img.example/dh.jpg" group-title="Movies: Action",Die Hard` + "\n" +
		testBase + "/movie/alice/alice-pw1/101.mkv\n"
	if !strings.Contains(withVOD, wantMovie) || strings.Contains(withVOD, "Cars") || strings.Contains(withVOD, "/series/") {
		t.Errorf("vod=1 playlist:\n%s", withVOD)
	}
	if !strings.HasPrefix(withVOD, plain[:strings.Index(plain, "\n")]) || !strings.Contains(withVOD, "/live/alice/alice-pw1/10.ts") {
		t.Errorf("channels missing from the vod playlist:\n%s", withVOD)
	}

	_, _, withSeries := get(t, h, q+"&series=1")
	if !strings.Contains(withSeries, `group-title="Series: The Show",The Show S01E01 Pilot`+"\n"+testBase+"/series/alice/alice-pw1/701.mkv\n") {
		t.Errorf("series=1 playlist:\n%s", withSeries)
	}
	if strings.Contains(withSeries, "\n#EXTINF:-1,Injected") {
		t.Error("an episode title injected a playlist line")
	}

	_, _, token := get(t, h, "/playlist/tok-alice.m3u?vod=1&series=1")
	if !strings.Contains(token, testBase+"/t/tok-alice/movie/101.mkv\n") || !strings.Contains(token, testBase+"/t/tok-alice/series/702.mkv\n") {
		t.Errorf("token playlist:\n%s", token)
	}
}
