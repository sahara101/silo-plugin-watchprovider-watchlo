package provider

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// batchLimit is Watchlo's limit on items in one history or rating write.
const batchLimit = 200

const timeLimitMessage = "Watchlo sync time limit reached; the event will be retried"

type itemResult struct {
	Index         int    `json:"index"`
	Status        string `json:"status"`
	Error         string `json:"error"`
	HistoryID     *int   `json:"historyId"`
	AlreadyExists bool   `json:"alreadyExists"`
}

type batchResponse struct {
	Results []itemResult `json:"results"`
}

// itemFault classifies the error Watchlo reported for one item of a batch.
func itemFault(message string) *pluginv1.WatchSyncFault {
	text := firstNonEmpty(message, "Watchlo refused this item")
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "not found"):
		return permanentFault(safeText(text, ""))
	case strings.Contains(lower, "must"), strings.Contains(lower, "needs"),
		strings.Contains(lower, "cannot"), strings.Contains(lower, "invalid"),
		strings.Contains(lower, "only"):
		return invalidRequestFault(safeText(text, ""))
	default:
		return temporaryFault("Watchlo could not save this item: " + safeText(text, ""))
	}
}

// writeBatches sends pending in batches of batchLimit to method path, with
// body built from each event, and settles every event from its result.
func (r *applyRun) writeBatches(
	ctx context.Context,
	path string,
	pending []pendingEvent,
	results *resultSet,
	item func(pendingEvent) map[string]any,
	settle func(pendingEvent, itemResult),
) *pluginv1.WatchSyncFault {
	for start := 0; start < len(pending); start += batchLimit {
		chunk := pending[start:min(start+batchLimit, len(pending))]
		if r.outOfTime() {
			for _, p := range chunk {
				results.fail(p.event, temporaryFault(timeLimitMessage))
			}
			continue
		}
		items := make([]map[string]any, 0, len(chunk))
		for _, p := range chunk {
			items = append(items, item(p))
		}
		var response batchResponse
		if err := r.client.send(ctx, http.MethodPost, path, map[string]any{"items": items}, &response); err != nil {
			fault := faultFor(err)
			if connectionWide(fault) {
				return fault
			}
			// Watchlo validates the whole body before writing anything, so a
			// refused batch wrote nothing and can be retried.
			if len(chunk) > 1 && resultFromFault("", fault).GetStatus() == pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED {
				fault = temporaryFault("Watchlo refused a batch that held this event; it will be retried")
			}
			for _, p := range chunk {
				results.fail(p.event, fault)
			}
			continue
		}
		for _, result := range response.Results {
			if result.Index >= 0 && result.Index < len(chunk) {
				settle(chunk[result.Index], result)
			}
		}
	}
	return nil
}

// watchService is Watchlo's service ID for plays recorded from Silo.
const watchService = "silo"

// markWatched adds plays. Watchlo keys an API play by title and exact play
// time, so a replayed event reports duplicate instead of adding a play.
func (r *applyRun) markWatched(ctx context.Context, pending []pendingEvent, results *resultSet) *pluginv1.WatchSyncFault {
	var plays []pendingEvent
	for _, p := range pending {
		if p.target.kind == "show" {
			results.reject(p.event, "Watchlo records plays of movies and episodes, not whole series")
			continue
		}
		plays = append(plays, p)
	}
	now := r.server.now().UTC()
	return r.writeBatches(ctx, "/history", plays, results,
		func(p pendingEvent) map[string]any {
			item := p.target.ref()
			// Watchlo shows this as the play's service. It is always silo,
			// whichever client played it, as Plex and Jellyfin plays are.
			item["watchService"] = watchService
			if occurred := p.event.GetOccurredAt(); occurred != nil && occurred.CheckValid() == nil && !occurred.AsTime().IsZero() {
				at := occurred.AsTime().UTC().Truncate(time.Second)
				if at.After(now) {
					at = now.Truncate(time.Second)
				}
				item["watchedAt"] = at.Format(time.RFC3339)
			}
			return item
		},
		func(p pendingEvent, result itemResult) {
			switch result.Status {
			case "added":
				results.applied(p.event)
			case "duplicate":
				results.unchanged(p.event)
			default:
				results.fail(p.event, itemFault(result.Error))
			}
		})
}

type resolveResponse struct {
	Media struct {
		ID int `json:"id"`
	} `json:"media"`
}

// watchloID returns Watchlo's ID for a movie or show, creating the title from
// TMDB when Watchlo does not hold it yet. found is false when Watchlo cannot
// identify the title.
func (r *applyRun) watchloID(ctx context.Context, kind string, i ids) (int, bool, *pluginv1.WatchSyncFault) {
	if i.Watchlo > 0 {
		return i.Watchlo, true, nil
	}
	body := map[string]any{"mediaType": kind}
	if i.TMDB > 0 {
		body["tmdbId"] = i.TMDB
	} else if i.IMDb != "" {
		body["imdbId"] = i.IMDb
	}
	var response resolveResponse
	if err := r.client.send(ctx, http.MethodPost, "/media/resolve", body, &response); err != nil {
		var status *statusError
		if errors.As(err, &status) && (status.status == http.StatusNotFound || status.status == http.StatusBadRequest) {
			return 0, false, nil
		}
		return 0, false, faultFor(err)
	}
	return response.Media.ID, response.Media.ID > 0, nil
}

type historyEntry struct {
	ID        int             `json:"id"`
	MediaType string          `json:"mediaType"`
	WatchedAt *time.Time      `json:"watchedAt"`
	Movie     *mediaSummary   `json:"movie"`
	Show      *mediaSummary   `json:"show"`
	Episode   *episodeSummary `json:"episode"`
}

type pagination struct {
	Page       int `json:"page"`
	TotalPages int `json:"totalPages"`
	Total      int `json:"total"`
}

type historyResponse struct {
	History    []historyEntry `json:"history"`
	Pagination pagination     `json:"pagination"`
}

// plays returns every play Watchlo holds for a movie or a show.
func (r *applyRun) plays(ctx context.Context, kind string, watchloID int) ([]historyEntry, *pluginv1.WatchSyncFault) {
	query := url.Values{"limit": {"1000"}}
	if kind == "movie" {
		query.Set("type", "movie")
		query.Set("movieId", itoa(watchloID))
	} else {
		query.Set("type", "episode")
		query.Set("showId", itoa(watchloID))
	}
	var out []historyEntry
	for page := 1; ; page++ {
		query.Set("page", itoa(page))
		var response historyResponse
		if err := r.client.get(ctx, "/history", query, &response); err != nil {
			return nil, faultFor(err)
		}
		out = append(out, response.History...)
		if page >= response.Pagination.TotalPages || len(response.History) == 0 {
			return out, nil
		}
	}
}

// markUnwatched removes every play of each title. A title Watchlo holds no
// play of is already in the desired state.
func (r *applyRun) markUnwatched(ctx context.Context, pending []pendingEvent, results *resultSet) *pluginv1.WatchSyncFault {
	type showPlays struct {
		entries []historyEntry
	}
	cache := map[string]*showPlays{}
	for _, p := range pending {
		if r.outOfTime() {
			results.fail(p.event, temporaryFault(timeLimitMessage))
			continue
		}
		if p.target.kind == "show" {
			results.reject(p.event, "Watchlo removes plays of movies and episodes, not whole series")
			continue
		}
		kind := "movie"
		if p.target.kind == "episode" {
			kind = "show"
		}
		cacheKey := titleKey(kind, p.target.ids)
		cached := cache[cacheKey]
		if cached == nil {
			id, found, fault := r.watchloID(ctx, kind, p.target.ids)
			if fault != nil {
				if connectionWide(fault) {
					return fault
				}
				results.fail(p.event, fault)
				continue
			}
			cached = &showPlays{}
			if found {
				entries, fault := r.plays(ctx, p.target.kind, id)
				if fault != nil {
					if connectionWide(fault) {
						return fault
					}
					results.fail(p.event, fault)
					continue
				}
				cached.entries = entries
			}
			cache[cacheKey] = cached
		}
		var remove []int
		var keep []historyEntry
		for _, entry := range cached.entries {
			if p.target.kind == "movie" || (entry.Episode != nil &&
				entry.Episode.Season == p.target.season && entry.Episode.Number == p.target.number) {
				remove = append(remove, entry.ID)
				continue
			}
			keep = append(keep, entry)
		}
		if len(remove) == 0 {
			results.unchanged(p.event)
			continue
		}
		if err := r.client.send(ctx, http.MethodPost, "/history/remove", map[string]any{"ids": remove}, nil); err != nil {
			fault := faultFor(err)
			if connectionWide(fault) {
				return fault
			}
			results.fail(p.event, fault)
			continue
		}
		cached.entries = keep
		results.applied(p.event)
	}
	return nil
}

type listItem struct {
	ID        int        `json:"id"`
	SortOrder int        `json:"sortOrder"`
	MediaType string     `json:"mediaType"`
	Title     string     `json:"title"`
	Year      int        `json:"year"`
	NotedAt   *time.Time `json:"notedAt"`
	IDs       struct {
		Watchlo struct {
			Movie int `json:"movie"`
			Show  int `json:"show"`
		} `json:"watchlo"`
		TMDB int    `json:"tmdb"`
		IMDb string `json:"imdb"`
	} `json:"ids"`
}

// titleIDs are the movie's or show's IDs of a movie or show item.
func (i listItem) titleIDs() ids {
	out := ids{TMDB: i.IDs.TMDB, IMDb: i.IDs.IMDb}
	if i.MediaType == "movie" {
		out.Watchlo = i.IDs.Watchlo.Movie
	} else {
		out.Watchlo = i.IDs.Watchlo.Show
	}
	return out
}

type watchlistResponse struct {
	Items []listItem `json:"items"`
}

func (r *applyRun) loadWatchlist(ctx context.Context) (*watchlistResponse, *pluginv1.WatchSyncFault) {
	if r.watchlist != nil {
		return r.watchlist, nil
	}
	var response watchlistResponse
	if err := r.client.get(ctx, "/lists/watchlist/items", nil, &response); err != nil {
		return nil, faultFor(err)
	}
	r.watchlist = &response
	return r.watchlist, nil
}

// addToWatchlist adds each title on its own: Watchlo stops a list write at
// the first item it refuses, so one request per title keeps every result
// attributable.
func (r *applyRun) addToWatchlist(ctx context.Context, pending []pendingEvent, results *resultSet) *pluginv1.WatchSyncFault {
	for _, p := range pending {
		if r.outOfTime() {
			results.fail(p.event, temporaryFault(timeLimitMessage))
			continue
		}
		if p.target.kind == "episode" {
			results.reject(p.event, "Watchlo watchlist sync covers movies and series")
			continue
		}
		item := map[string]any{"mediaType": p.target.kind}
		if p.target.ids.TMDB > 0 {
			item["tmdbId"] = p.target.ids.TMDB
		} else {
			// The list API takes TMDB or Watchlo IDs only.
			id, found, fault := r.watchloID(ctx, p.target.kind, p.target.ids)
			if fault != nil {
				if connectionWide(fault) {
					return fault
				}
				results.fail(p.event, fault)
				continue
			}
			if !found {
				results.fail(p.event, permanentFault("Watchlo could not find this title"))
				continue
			}
			item[p.target.kind+"Id"] = id
		}
		var response struct {
			Results []itemResult `json:"results"`
		}
		if err := r.client.send(ctx, http.MethodPost, "/lists/watchlist/items", map[string]any{"item": item}, &response); err != nil {
			fault := faultFor(err)
			if connectionWide(fault) {
				return fault
			}
			if fault.GetCode() == pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST {
				// Watchlo refuses series the profile already started: those
				// live in its Progress view instead of the watchlist.
				fault = permanentFault(fault.GetSafeMessage())
			}
			results.fail(p.event, fault)
			continue
		}
		r.watchlist = nil
		if len(response.Results) > 0 && response.Results[0].AlreadyExists {
			results.unchanged(p.event)
		} else {
			results.applied(p.event)
		}
	}
	return nil
}

func (r *applyRun) removeFromWatchlist(ctx context.Context, pending []pendingEvent, results *resultSet) *pluginv1.WatchSyncFault {
	watchlist, fault := r.loadWatchlist(ctx)
	if fault != nil {
		if connectionWide(fault) {
			return fault
		}
		for _, p := range pending {
			results.fail(p.event, fault)
		}
		return nil
	}
	var itemIDs []int
	var removing []pendingEvent
	for _, p := range pending {
		if p.target.kind == "episode" {
			results.reject(p.event, "Watchlo watchlist sync covers movies and series")
			continue
		}
		found := false
		for _, item := range watchlist.Items {
			if item.MediaType == p.target.kind && p.target.matches(item.titleIDs()) {
				itemIDs = append(itemIDs, item.ID)
				found = true
			}
		}
		if !found {
			results.unchanged(p.event)
			continue
		}
		removing = append(removing, p)
	}
	if len(itemIDs) == 0 {
		return nil
	}
	if err := r.client.send(ctx, http.MethodDelete, "/lists/watchlist/items", map[string]any{"itemIds": itemIDs}, nil); err != nil {
		fault := faultFor(err)
		if connectionWide(fault) {
			return fault
		}
		for _, p := range removing {
			results.fail(p.event, fault)
		}
		return nil
	}
	r.watchlist = nil
	for _, p := range removing {
		results.applied(p.event)
	}
	return nil
}

// writeRatings sets or removes ratings. Both are convergent: Watchlo reports
// unchanged for the rating an item already has and not_rated for a removal
// of a rating that is absent.
func (r *applyRun) writeRatings(ctx context.Context, pending []pendingEvent, results *resultSet, removing bool) *pluginv1.WatchSyncFault {
	path := "/ratings"
	if removing {
		path = "/ratings/remove"
	}
	var valid []pendingEvent
	for _, p := range pending {
		if !removing && (p.event.GetRating() < 1 || p.event.GetRating() > 10) {
			results.reject(p.event, "Rating must be from 1 to 10")
			continue
		}
		valid = append(valid, p)
	}
	return r.writeBatches(ctx, path, valid, results,
		func(p pendingEvent) map[string]any {
			item := p.target.ref()
			if !removing {
				item["rating"] = p.event.GetRating()
				if occurred := p.event.GetOccurredAt(); occurred != nil && occurred.CheckValid() == nil && !occurred.AsTime().IsZero() {
					item["ratedAt"] = occurred.AsTime().UTC().Format(time.RFC3339)
				}
			}
			return item
		},
		func(p pendingEvent, result itemResult) {
			switch result.Status {
			case "set", "removed":
				results.applied(p.event)
			case "unchanged", "not_rated":
				results.unchanged(p.event)
			default:
				results.fail(p.event, itemFault(result.Error))
			}
		})
}

type playbackEntry struct {
	ID         int             `json:"id"`
	MediaType  string          `json:"mediaType"`
	PositionMs int64           `json:"positionMs"`
	DurationMs int64           `json:"durationMs"`
	Progress   float64         `json:"progress"`
	UpdatedAt  *time.Time      `json:"updatedAt"`
	Movie      *mediaSummary   `json:"movie"`
	Show       *mediaSummary   `json:"show"`
	Episode    *episodeSummary `json:"episode"`
}

type playbackResponse struct {
	Playback []playbackEntry `json:"playback"`
}

func (r *applyRun) loadPlayback(ctx context.Context) (*playbackResponse, *pluginv1.WatchSyncFault) {
	if r.playback != nil {
		return r.playback, nil
	}
	var response playbackResponse
	if err := r.client.get(ctx, "/playback", nil, &response); err != nil {
		return nil, faultFor(err)
	}
	r.playback = &response
	return r.playback, nil
}

func (t target) matchesPlayback(entry playbackEntry) bool {
	switch t.kind {
	case "movie":
		return entry.Movie != nil && t.matches(entry.Movie.IDs)
	case "episode":
		return entry.Show != nil && entry.Episode != nil && t.matches(entry.Show.IDs) &&
			entry.Episode.Season == t.season && entry.Episode.Number == t.number
	}
	return false
}

// scrobble saves the playback position as Watchlo's resume point. A finished
// stop clears the resume point; the play itself reaches Watchlo through
// MARK_WATCHED. Saving a position is an upsert, so a replay converges.
func (r *applyRun) scrobble(ctx context.Context, pending []pendingEvent, results *resultSet) *pluginv1.WatchSyncFault {
	for _, p := range pending {
		if r.outOfTime() {
			results.fail(p.event, temporaryFault(timeLimitMessage))
			continue
		}
		if p.target.kind == "show" {
			results.reject(p.event, "Watchlo saves playback progress for movies and episodes")
			continue
		}
		event := p.event
		if event.GetOperation() == pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP && event.GetCompleted() {
			// Silo treats a completed stop as the provider recording the
			// watch and skips its own watched export, so the play must be
			// added here. The resume point is cleared only once the play is
			// saved, so a failed write keeps it for the retry.
			if fault := r.markWatched(ctx, []pendingEvent{p}, results); fault != nil {
				return fault
			}
			if !results.settled(event) {
				continue
			}
			if fault := r.clearPlayback(ctx, p, results); fault != nil {
				return fault
			}
			continue
		}
		durationMs := int64(math.Round(event.GetDurationSeconds() * 1000))
		positionMs := int64(math.Round(event.GetPositionSeconds() * 1000))
		if durationMs <= 0 {
			results.unchanged(event)
			continue
		}
		positionMs = min(max(positionMs, 0), durationMs)
		body := map[string]any{"item": p.target.ref(), "positionMs": positionMs, "durationMs": durationMs}
		if err := r.client.send(ctx, http.MethodPut, "/playback", body, nil); err != nil {
			fault := faultFor(err)
			if connectionWide(fault) {
				return fault
			}
			results.fail(event, fault)
			continue
		}
		r.playback = nil
		results.applied(event)
	}
	return nil
}

func (r *applyRun) clearPlayback(ctx context.Context, p pendingEvent, results *resultSet) *pluginv1.WatchSyncFault {
	playback, fault := r.loadPlayback(ctx)
	if fault != nil {
		if connectionWide(fault) {
			return fault
		}
		results.fail(p.event, fault)
		return nil
	}
	cleared := false
	for _, entry := range playback.Playback {
		if !p.target.matchesPlayback(entry) {
			continue
		}
		if err := r.client.send(ctx, http.MethodDelete, "/playback/"+itoa(entry.ID), nil, nil); err != nil {
			var status *statusError
			if errors.As(err, &status) && status.status == http.StatusNotFound {
				continue
			}
			fault := faultFor(err)
			if connectionWide(fault) {
				return fault
			}
			results.fail(p.event, fault)
			return nil
		}
		cleared = true
	}
	r.playback = nil
	if cleared {
		results.applied(p.event)
	} else if _, ok := results.results[p.event]; !ok {
		results.unchanged(p.event)
	}
	return nil
}
