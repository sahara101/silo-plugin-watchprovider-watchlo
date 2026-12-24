package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const testToken = "wlo_test_token"

// fakeWatchlo is an in-memory Watchlo v1 API: enough of it for the plugin.
type fakeWatchlo struct {
	mu        sync.Mutex
	pageSize  int
	plays     []fakePlay
	nextID    int
	watchlist []fakeListItem
	ratings   map[string]int // "movie:603" / "show:1399"
	playback  map[string]fakePlayback
	rateLimit int // answer this many requests with 429 first
	requests  []string
	bodies    []map[string]any
}

type fakePlay struct {
	id      int
	kind    string // movie or episode
	tmdb    int    // movie or show TMDB ID
	season  int
	number  int
	watched time.Time
	service string
}

type fakeListItem struct {
	id   int
	kind string
	tmdb int
}

type fakePlayback struct {
	id                   int
	kind                 string
	tmdb, season, number int
	position, duration   int64
}

func newFake() *fakeWatchlo {
	return &fakeWatchlo{pageSize: 1000, nextID: 100, ratings: map[string]int{}, playback: map[string]fakePlayback{}}
}

func summary(kind string, tmdb int) map[string]any {
	// Watchlo IDs are the TMDB ID plus an offset so tests can tell them apart.
	return map[string]any{"id": tmdb + 5000, "title": kind + " " + strconv.Itoa(tmdb), "year": 2020,
		"ids": map[string]any{"watchlo": tmdb + 5000, "tmdb": tmdb, "imdb": nil, "trakt": nil}}
}

func intOf(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case string:
		i, _ := strconv.Atoi(n)
		return i
	}
	return 0
}

func (f *fakeWatchlo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.bodies = append(f.bodies, body)
	write := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		write(401, map[string]any{"error": "Unauthorized"})
		return
	}
	if f.rateLimit > 0 {
		f.rateLimit--
		w.Header().Set("Retry-After", "60")
		write(429, map[string]any{"error": "Too many requests"})
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/v1")
	q := r.URL.Query()
	switch {
	case path == "/me":
		write(200, map[string]any{"user": map[string]any{"id": "user-1", "username": "sahara", "name": "Sahara"}})
	case path == "/history" && r.Method == http.MethodPost:
		var results []map[string]any
		for i, raw := range body["items"].([]any) {
			item := raw.(map[string]any)
			at, _ := time.Parse(time.RFC3339, item["watchedAt"].(string))
			p := fakePlay{kind: item["mediaType"].(string), watched: at}
			p.service, _ = item["watchService"].(string)
			if p.kind == "movie" {
				p.tmdb = intOf(item["tmdbId"])
			} else {
				p.tmdb, p.season, p.number = intOf(item["showTmdbId"]), intOf(item["seasonNumber"]), intOf(item["episodeNumber"])
			}
			if p.tmdb == 999 {
				results = append(results, map[string]any{"index": i, "status": "error", "error": "Movie not found."})
				continue
			}
			dup := false
			for _, existing := range f.plays {
				if existing.kind == p.kind && existing.tmdb == p.tmdb && existing.season == p.season &&
					existing.number == p.number && existing.watched.Equal(p.watched) {
					dup = true
				}
			}
			if dup {
				results = append(results, map[string]any{"index": i, "status": "duplicate", "historyId": nil})
				continue
			}
			f.nextID++
			p.id = f.nextID
			f.plays = append(f.plays, p)
			results = append(results, map[string]any{"index": i, "status": "added", "historyId": p.id})
		}
		write(200, map[string]any{"results": results})
	case path == "/history":
		var rows []map[string]any
		for _, p := range f.plays {
			if t := q.Get("type"); t != "" && t != p.kind {
				continue
			}
			if id := q.Get("movieId"); id != "" && (p.kind != "movie" || strconv.Itoa(p.tmdb+5000) != id) {
				continue
			}
			if id := q.Get("showId"); id != "" && (p.kind != "episode" || strconv.Itoa(p.tmdb+5000) != id) {
				continue
			}
			row := map[string]any{"id": p.id, "mediaType": p.kind, "watchedAt": p.watched.Format(time.RFC3339)}
			if p.kind == "movie" {
				row["movie"] = summary("movie", p.tmdb)
			} else {
				row["show"] = summary("show", p.tmdb)
				row["episode"] = map[string]any{"id": p.id + 9000, "season": p.season, "number": p.number, "title": "Ep"}
			}
			rows = append(rows, row)
		}
		page, _ := strconv.Atoi(q.Get("page"))
		if page < 1 {
			page = 1
		}
		start, end := min((page-1)*f.pageSize, len(rows)), min(page*f.pageSize, len(rows))
		total := max((len(rows)+f.pageSize-1)/f.pageSize, 1)
		write(200, map[string]any{"history": rows[start:end], "pagination": map[string]any{"page": page, "totalPages": total, "total": len(rows)}})
	case path == "/history/remove":
		removed := 0
		for _, raw := range body["ids"].([]any) {
			for i, p := range f.plays {
				if p.id == intOf(raw) {
					f.plays = append(f.plays[:i], f.plays[i+1:]...)
					removed++
					break
				}
			}
		}
		write(200, map[string]any{"deleted": removed, "notFound": []int{}})
	case path == "/media/resolve":
		tmdb := intOf(body["tmdbId"])
		if tmdb == 0 {
			write(404, map[string]any{"error": "Media not found"})
			return
		}
		write(200, map[string]any{"media": map[string]any{"id": tmdb + 5000}})
	case path == "/lists/watchlist/items" && r.Method == http.MethodGet:
		var items []map[string]any
		for i, item := range f.watchlist {
			s := summary(item.kind, item.tmdb)
			ids := map[string]any{"watchlo": map[string]any{"movie": nil, "show": nil}, "tmdb": item.tmdb, "imdb": nil}
			ids["watchlo"].(map[string]any)[item.kind] = item.tmdb + 5000
			items = append(items, map[string]any{"id": item.id, "sortOrder": i, "mediaType": item.kind, "title": s["title"], "year": 2020, "ids": ids})
		}
		write(200, map[string]any{"items": items})
	case path == "/lists/watchlist/items" && r.Method == http.MethodPost:
		item := body["item"].(map[string]any)
		kind, tmdb := item["mediaType"].(string), intOf(item["tmdbId"])
		if tmdb == 0 {
			tmdb = intOf(item[kind+"Id"]) - 5000
		}
		if tmdb == 777 {
			write(400, map[string]any{"error": "Already started shows use Progress instead"})
			return
		}
		for _, existing := range f.watchlist {
			if existing.kind == kind && existing.tmdb == tmdb {
				write(200, map[string]any{"results": []map[string]any{{"alreadyExists": true, "itemId": existing.id}}})
				return
			}
		}
		f.nextID++
		f.watchlist = append(f.watchlist, fakeListItem{id: f.nextID, kind: kind, tmdb: tmdb})
		write(200, map[string]any{"results": []map[string]any{{"itemId": f.nextID}}})
	case path == "/lists/watchlist/items" && r.Method == http.MethodDelete:
		for _, raw := range body["itemIds"].([]any) {
			for i, item := range f.watchlist {
				if item.id == intOf(raw) {
					f.watchlist = append(f.watchlist[:i], f.watchlist[i+1:]...)
					break
				}
			}
		}
		write(200, map[string]any{"removedItemIds": body["itemIds"]})
	case path == "/ratings" && r.Method == http.MethodGet:
		var rows []map[string]any
		for key, value := range f.ratings {
			kind, id, _ := strings.Cut(key, ":")
			if kind != q.Get("type") {
				continue
			}
			tmdb, _ := strconv.Atoi(id)
			row := map[string]any{"mediaType": kind, "rating": value, "ratedAt": "2026-01-01T00:00:00Z"}
			row[kind] = summary(kind, tmdb)
			rows = append(rows, row)
		}
		write(200, map[string]any{"ratings": rows, "pagination": map[string]any{"page": 1, "totalPages": 1}})
	case path == "/ratings" || path == "/ratings/remove":
		var results []map[string]any
		for i, raw := range body["items"].([]any) {
			item := raw.(map[string]any)
			key := item["mediaType"].(string) + ":" + strconv.Itoa(intOf(item["tmdbId"]))
			current, has := f.ratings[key]
			switch {
			case path == "/ratings/remove" && has:
				delete(f.ratings, key)
				results = append(results, map[string]any{"index": i, "status": "removed"})
			case path == "/ratings/remove":
				results = append(results, map[string]any{"index": i, "status": "not_rated"})
			case has && current == intOf(item["rating"]):
				results = append(results, map[string]any{"index": i, "status": "unchanged"})
			default:
				f.ratings[key] = intOf(item["rating"])
				results = append(results, map[string]any{"index": i, "status": "set"})
			}
		}
		write(200, map[string]any{"results": results})
	case path == "/playback" && r.Method == http.MethodPut:
		item := body["item"].(map[string]any)
		p := fakePlayback{kind: item["mediaType"].(string), position: int64(intOf(body["positionMs"])), duration: int64(intOf(body["durationMs"]))}
		if p.kind == "movie" {
			p.tmdb = intOf(item["tmdbId"])
		} else {
			p.tmdb, p.season, p.number = intOf(item["showTmdbId"]), intOf(item["seasonNumber"]), intOf(item["episodeNumber"])
		}
		key := p.kind + ":" + strconv.Itoa(p.tmdb) + ":" + strconv.Itoa(p.season) + ":" + strconv.Itoa(p.number)
		if existing, ok := f.playback[key]; ok {
			p.id = existing.id
		} else {
			f.nextID++
			p.id = f.nextID
		}
		f.playback[key] = p
		write(200, map[string]any{"playback": map[string]any{"id": p.id}})
	case path == "/playback":
		var rows []map[string]any
		for _, p := range f.playback {
			row := map[string]any{"id": p.id, "mediaType": p.kind, "positionMs": p.position, "durationMs": p.duration,
				"progress": float64(p.position) / float64(p.duration) * 100, "updatedAt": "2026-01-02T00:00:00Z"}
			if p.kind == "movie" {
				row["movie"] = summary("movie", p.tmdb)
			} else {
				row["show"] = summary("show", p.tmdb)
				row["episode"] = map[string]any{"id": 1, "season": p.season, "number": p.number}
			}
			rows = append(rows, row)
		}
		write(200, map[string]any{"playback": rows})
	case strings.HasPrefix(path, "/playback/") && r.Method == http.MethodDelete:
		id, _ := strconv.Atoi(strings.TrimPrefix(path, "/playback/"))
		for key, p := range f.playback {
			if p.id == id {
				delete(f.playback, key)
				write(200, map[string]any{"deleted": 1})
				return
			}
		}
		write(404, map[string]any{"error": "Playback progress not found."})
	default:
		write(404, map[string]any{"error": "no route " + r.Method + " " + path})
	}
}

func setup(t *testing.T) (*fakeWatchlo, *Server, *pluginv1.WatchSyncAuthenticatedContext) {
	t.Helper()
	fake := newFake()
	httpServer := httptest.NewServer(fake)
	t.Cleanup(httpServer.Close)
	server := NewServer(httpServer.Client())
	server.baseURL = httpServer.URL
	server.now = func() time.Time { return time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC) }
	auth := &pluginv1.WatchSyncAuthenticatedContext{
		CapabilityId: capabilityID,
		Credentials:  &pluginv1.WatchSyncCredentials{AccessToken: testToken},
	}
	return fake, server, auth
}

func movie(tmdb string) *pluginv1.WatchSyncMedia {
	return &pluginv1.WatchSyncMedia{MediaType: pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE, ExternalIds: map[string]string{"tmdb": tmdb}}
}

func series(tmdb string) *pluginv1.WatchSyncMedia {
	return &pluginv1.WatchSyncMedia{MediaType: pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_SERIES, ExternalIds: map[string]string{"tmdb": tmdb}}
}

func episode(showTMDB string, season, number int32) *pluginv1.WatchSyncMedia {
	return &pluginv1.WatchSyncMedia{
		MediaType:         pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE,
		SeriesExternalIds: map[string]string{"tmdb": showTMDB},
		SeasonNumber:      season,
		EpisodeNumber:     number,
	}
}

func event(id string, op pluginv1.WatchSyncOperation, media *pluginv1.WatchSyncMedia) *pluginv1.WatchSyncEvent {
	return &pluginv1.WatchSyncEvent{
		EventId:    id,
		Operation:  op,
		Media:      media,
		OccurredAt: timestamppb.New(time.Date(2026, 12, 20, 20, 0, 0, 0, time.UTC)),
	}
}

func apply(t *testing.T, server *Server, auth *pluginv1.WatchSyncAuthenticatedContext, events ...*pluginv1.WatchSyncEvent) *pluginv1.WatchSyncApplyEventsResponse {
	t.Helper()
	response, err := server.ApplyEvents(context.Background(), &pluginv1.WatchSyncApplyEventsRequest{Context: auth, Events: events})
	if err != nil {
		t.Fatalf("ApplyEvents: %v", err)
	}
	return response
}

func statuses(response *pluginv1.WatchSyncApplyEventsResponse) []pluginv1.WatchSyncApplyStatus {
	out := make([]pluginv1.WatchSyncApplyStatus, 0, len(response.GetResults()))
	for _, result := range response.GetResults() {
		out = append(out, result.GetStatus())
	}
	return out
}

const (
	applied   = pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED
	noChange  = pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE
	retry     = pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY
	rejected  = pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED
	watched   = pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED
	unwatched = pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_UNWATCHED
)

func expectStatuses(t *testing.T, response *pluginv1.WatchSyncApplyEventsResponse, want ...pluginv1.WatchSyncApplyStatus) {
	t.Helper()
	if response.GetFault() != nil {
		t.Fatalf("unexpected fault: %v", response.GetFault())
	}
	got := statuses(response)
	if len(got) != len(want) {
		t.Fatalf("statuses = %v, want %v (%v)", got, want, response.GetResults())
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("status %d = %v, want %v (%v)", i, got[i], want[i], response.GetResults()[i])
		}
	}
}

func TestExchangeAPIKey(t *testing.T) {
	_, server, _ := setup(t)
	response, _ := server.ExchangeAPIKey(context.Background(), &pluginv1.WatchSyncExchangeAPIKeyRequest{
		CapabilityId: capabilityID, ApiKey: " " + testToken + " ",
	})
	if response.GetFault() != nil || response.GetCredentials().GetAccessToken() != testToken ||
		response.GetAccount().GetExternalSubject() != "user-1" || response.GetAccount().GetUsername() != "sahara" {
		t.Fatalf("exchange = %v", response)
	}
	bad, _ := server.ExchangeAPIKey(context.Background(), &pluginv1.WatchSyncExchangeAPIKeyRequest{
		CapabilityId: capabilityID, ApiKey: "wlo_wrong",
	})
	if bad.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL || bad.GetCredentials() != nil {
		t.Fatalf("bad exchange = %v", bad)
	}
	if strings.Contains(bad.GetFault().GetSafeMessage(), "wlo_wrong") {
		t.Fatal("fault leaks the token")
	}
}

func TestMarkWatchedIsIdempotent(t *testing.T) {
	fake, server, auth := setup(t)
	events := []*pluginv1.WatchSyncEvent{
		event("1", watched, movie("603")),
		event("2", watched, episode("1399", 1, 2)),
		event("3", watched, movie("999")),
		event("4", watched, &pluginv1.WatchSyncMedia{MediaType: pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE}),
	}
	expectStatuses(t, apply(t, server, auth, events...), applied, applied, rejected, rejected)
	expectStatuses(t, apply(t, server, auth, events[:2]...), noChange, noChange)
	if len(fake.plays) != 2 {
		t.Fatalf("plays = %v", fake.plays)
	}
	for _, play := range fake.plays {
		if play.service != "silo" {
			t.Fatalf("play %v has service %q, want silo", play, play.service)
		}
	}
	sent := fake.bodies[0]["items"].([]any)[1].(map[string]any)
	if sent["showTmdbId"] != float64(1399) || sent["seasonNumber"] != float64(1) || sent["episodeNumber"] != float64(2) ||
		sent["watchedAt"] != "2026-12-20T20:00:00Z" {
		t.Fatalf("episode item = %v", sent)
	}
}

func TestMarkUnwatchedRemovesOnlyThatEpisode(t *testing.T) {
	fake, server, auth := setup(t)
	apply(t, server, auth, event("1", watched, episode("1399", 1, 1)), event("2", watched, episode("1399", 1, 2)))
	response := apply(t, server, auth,
		event("3", unwatched, episode("1399", 1, 2)),
		event("4", unwatched, episode("1399", 1, 5)),
		event("5", unwatched, movie("42")),
	)
	expectStatuses(t, response, applied, noChange, noChange)
	if len(fake.plays) != 1 || fake.plays[0].number != 1 {
		t.Fatalf("plays = %v", fake.plays)
	}
}

func TestWatchlist(t *testing.T) {
	fake, server, auth := setup(t)
	add := pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_ADD_TO_WATCHLIST
	remove := pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_REMOVE_FROM_WATCHLIST
	expectStatuses(t, apply(t, server, auth,
		event("1", add, movie("603")), event("2", add, series("1399")), event("3", add, movie("603")),
		event("4", add, series("777")), event("5", add, episode("1399", 1, 1)),
	), applied, applied, noChange, rejected, rejected)
	if len(fake.watchlist) != 2 {
		t.Fatalf("watchlist = %v", fake.watchlist)
	}
	list, _ := server.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
		Context: auth, StateKinds: []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST},
	})
	if len(list.GetItems()) != 2 || list.GetItems()[1].GetProviderItemKey() != "show:tmdb:1399" ||
		list.GetItems()[1].GetMedia().GetMediaType() != pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_SERIES || !list.GetCompleteSnapshot() {
		t.Fatalf("watchlist state = %v", list)
	}
	expectStatuses(t, apply(t, server, auth, event("6", remove, series("1399")), event("7", remove, movie("1"))), applied, noChange)
	if len(fake.watchlist) != 1 || fake.watchlist[0].tmdb != 603 {
		t.Fatalf("watchlist after remove = %v", fake.watchlist)
	}
}

func TestRatings(t *testing.T) {
	fake, server, auth := setup(t)
	set := pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SET_RATING
	clear := pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_REMOVE_RATING
	rate := func(id string, media *pluginv1.WatchSyncMedia, value int32) *pluginv1.WatchSyncEvent {
		e := event(id, set, media)
		e.Rating = value
		return e
	}
	expectStatuses(t, apply(t, server, auth, rate("1", movie("603"), 9), rate("2", series("1399"), 8), rate("3", movie("1"), 0)), applied, applied, rejected)
	expectStatuses(t, apply(t, server, auth, rate("4", movie("603"), 9)), noChange)
	if fake.ratings["movie:603"] != 9 || fake.ratings["show:1399"] != 8 {
		t.Fatalf("ratings = %v", fake.ratings)
	}

	first, _ := server.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
		Context: auth, StateKinds: []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_RATING},
	})
	second, _ := server.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
		Context: auth, PageToken: first.GetNextPageToken(),
		StateKinds: []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_RATING},
	})
	if len(first.GetItems()) != 1 || first.GetItems()[0].GetRating().GetRating() != 9 ||
		len(second.GetItems()) != 1 || second.GetItems()[0].GetProviderItemKey() != "show:tmdb:1399" || second.GetNextPageToken() != "" {
		t.Fatalf("rating pages = %v / %v", first, second)
	}

	expectStatuses(t, apply(t, server, auth, event("5", clear, movie("603")), event("6", clear, movie("603"))), applied, noChange)
}

func TestScrobble(t *testing.T) {
	fake, server, auth := setup(t)
	pause := event("1", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_PAUSE, movie("603"))
	pause.PositionSeconds, pause.DurationSeconds = 600, 8160
	expectStatuses(t, apply(t, server, auth, pause, proto.Clone(pause).(*pluginv1.WatchSyncEvent)), applied, applied)
	if len(fake.playback) != 1 {
		t.Fatalf("playback = %v", fake.playback)
	}

	progress, _ := server.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
		Context: auth, StateKinds: []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_PROGRESS},
	})
	if len(progress.GetItems()) != 1 || progress.GetItems()[0].GetProgress().GetProgressPercent() < 7 ||
		progress.GetItems()[0].GetProviderItemKey() != "movie:tmdb:603" {
		t.Fatalf("progress = %v", progress)
	}

	stop := event("2", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP, movie("603"))
	stop.Completed = true
	again := proto.Clone(stop).(*pluginv1.WatchSyncEvent)
	again.EventId = "3"
	expectStatuses(t, apply(t, server, auth, stop, again), applied, noChange)
	if len(fake.playback) != 0 {
		t.Fatalf("playback after stop = %v", fake.playback)
	}
	// Silo skips its own watched export after a completed stop, so the stop
	// must record the play.
	if len(fake.plays) != 1 || fake.plays[0].kind != "movie" || fake.plays[0].tmdb != 603 {
		t.Fatalf("plays after stop = %v", fake.plays)
	}
}

func TestCompletedEpisodeStopRecordsPlay(t *testing.T) {
	fake, server, auth := setup(t)
	pause := event("1", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_PAUSE, episode("2287", 1, 29))
	pause.PositionSeconds, pause.DurationSeconds = 753, 1518
	expectStatuses(t, apply(t, server, auth, pause), applied)

	stop := event("2", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP, episode("2287", 1, 29))
	stop.PositionSeconds, stop.DurationSeconds, stop.Completed = 1518, 1518, true
	expectStatuses(t, apply(t, server, auth, stop), applied)
	if len(fake.plays) != 1 || fake.plays[0].kind != "episode" || fake.plays[0].tmdb != 2287 ||
		fake.plays[0].season != 1 || fake.plays[0].number != 29 || fake.plays[0].service != "silo" {
		t.Fatalf("plays = %v", fake.plays)
	}
	if len(fake.playback) != 0 {
		t.Fatalf("playback = %v", fake.playback)
	}
}

func TestCompletedStopKeepsResumePointWhenPlayFails(t *testing.T) {
	fake, server, auth := setup(t)
	pause := event("1", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_PAUSE, movie("999"))
	pause.PositionSeconds, pause.DurationSeconds = 600, 8160
	expectStatuses(t, apply(t, server, auth, pause), applied)

	stop := event("2", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP, movie("999"))
	stop.Completed = true
	response := apply(t, server, auth, stop)
	if status := response.GetResults()[0].GetStatus(); status == applied || status == noChange {
		t.Fatalf("status = %v, want a failure", status)
	}
	if len(fake.playback) != 1 || len(fake.plays) != 0 {
		t.Fatalf("playback = %v, plays = %v", fake.playback, fake.plays)
	}
}

func TestWatchedTraversalPages(t *testing.T) {
	fake, server, auth := setup(t)
	fake.pageSize = 2
	apply(t, server, auth, event("1", watched, movie("603")), event("2", watched, episode("1399", 1, 1)), event("3", watched, episode("1399", 1, 2)))
	var keys []string
	token := ""
	for page := 0; page < 5; page++ {
		response, _ := server.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{Context: auth, PageToken: token})
		if response.GetFault() != nil || !response.GetCompleteSnapshot() {
			t.Fatalf("page %d = %v", page, response)
		}
		for _, item := range response.GetItems() {
			keys = append(keys, item.GetProviderItemKey())
			if item.GetWatched().GetPlayCount() != 1 || item.GetWatched().GetLastWatchedAt() == nil {
				t.Fatalf("watched state = %v", item)
			}
		}
		if token = response.GetNextPageToken(); token == "" {
			break
		}
	}
	want := "movie:tmdb:603,episode:tmdb:1399:s1:e1,episode:tmdb:1399:s1:e2"
	if strings.Join(keys, ",") != want {
		t.Fatalf("keys = %v, want %v", keys, want)
	}
	parsed, ok := parseKey("episode:tmdb:1399:s1:e2")
	if !ok || parsed.ids.TMDB != 1399 || parsed.season != 1 || parsed.number != 2 {
		t.Fatalf("parseKey = %v %v", parsed, ok)
	}
}

func TestProviderItemKeyFallback(t *testing.T) {
	fake, server, auth := setup(t)
	e := event("1", watched, &pluginv1.WatchSyncMedia{MediaType: pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE})
	e.ProviderItemKey = "episode:tmdb:1399:s2:e3"
	expectStatuses(t, apply(t, server, auth, e), applied)
	if fake.plays[0].tmdb != 1399 || fake.plays[0].season != 2 || fake.plays[0].number != 3 {
		t.Fatalf("plays = %v", fake.plays)
	}
}

func TestRateLimitDefersRemainingEvents(t *testing.T) {
	fake, server, auth := setup(t)
	fake.rateLimit = 1
	response := apply(t, server, auth,
		event("1", watched, movie("603")),
		event("2", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_ADD_TO_WATCHLIST, movie("603")),
	)
	expectStatuses(t, response, retry, retry)
	if code := response.GetResults()[0].GetFault().GetCode(); code != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED {
		t.Fatalf("fault code = %v", code)
	}
	if len(fake.requests) != 1 {
		t.Fatalf("requests after rate limit = %v", fake.requests)
	}
}

func TestRevokedTokenFailsTheCall(t *testing.T) {
	_, server, auth := setup(t)
	auth.Credentials.AccessToken = "wlo_revoked"
	response := apply(t, server, auth, event("1", watched, movie("603")))
	if response.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL || len(response.GetResults()) != 0 {
		t.Fatalf("response = %v", response)
	}
}
