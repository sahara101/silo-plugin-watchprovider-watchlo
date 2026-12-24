package provider

import (
	"fmt"
	"strconv"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// ids are the identifiers Watchlo returns for a movie or show.
type ids struct {
	Watchlo int    `json:"watchlo"`
	TMDB    int    `json:"tmdb"`
	IMDb    string `json:"imdb"`
}

func (i ids) empty() bool { return i.TMDB <= 0 && i.IMDb == "" && i.Watchlo <= 0 }

// external reports whether Silo can match the title: Watchlo's own ID means
// nothing to Silo.
func (i ids) external() bool { return i.TMDB > 0 || i.IMDb != "" }

type mediaSummary struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
	Year  int    `json:"year"`
	IDs   ids    `json:"ids"`
}

type episodeSummary struct {
	ID     int    `json:"id"`
	Season int    `json:"season"`
	Number int    `json:"number"`
	Title  string `json:"title"`
}

// idsFromSilo reads the TMDB and IMDb IDs Silo sends for a title.
func idsFromSilo(external map[string]string) ids {
	out := ids{TMDB: parseInt(external["tmdb"])}
	if imdb := strings.TrimSpace(external["imdb"]); strings.HasPrefix(imdb, "tt") {
		out.IMDb = imdb
	}
	return out
}

func externalIDs(i ids) map[string]string {
	out := map[string]string{}
	if i.TMDB > 0 {
		out["tmdb"] = strconv.Itoa(i.TMDB)
	}
	if i.IMDb != "" {
		out["imdb"] = i.IMDb
	}
	return out
}

// Provider item keys. Silo stores them, so their format must stay stable.

func titleKey(kind string, i ids) string {
	switch {
	case i.TMDB > 0:
		return kind + ":tmdb:" + strconv.Itoa(i.TMDB)
	case i.IMDb != "":
		return kind + ":imdb:" + i.IMDb
	case i.Watchlo > 0:
		return kind + ":watchlo:" + strconv.Itoa(i.Watchlo)
	}
	return ""
}

func episodeKey(show ids, season, number int) string {
	base := titleKey("show", show)
	if base == "" {
		return ""
	}
	return fmt.Sprintf("episode:%s:s%d:e%d", strings.TrimPrefix(base, "show:"), season, number)
}

// parsedKey is what a provider item key names.
type parsedKey struct {
	kind   string // movie, show, or episode
	ids    ids
	season int
	number int
}

func parseKey(key string) (parsedKey, bool) {
	parts := strings.Split(strings.TrimSpace(key), ":")
	if len(parts) < 3 {
		return parsedKey{}, false
	}
	out := parsedKey{kind: parts[0]}
	switch parts[1] {
	case "tmdb":
		out.ids.TMDB = parseInt(parts[2])
	case "imdb":
		out.ids.IMDb = parts[2]
	case "watchlo":
		out.ids.Watchlo = parseInt(parts[2])
	default:
		return parsedKey{}, false
	}
	switch out.kind {
	case "movie", "show":
		return out, len(parts) == 3 && !out.ids.empty()
	case "episode":
		if len(parts) != 5 || !strings.HasPrefix(parts[3], "s") || !strings.HasPrefix(parts[4], "e") {
			return parsedKey{}, false
		}
		season, err1 := strconv.Atoi(parts[3][1:])
		number, err2 := strconv.Atoi(parts[4][1:])
		if err1 != nil || err2 != nil || season < 0 || number <= 0 {
			return parsedKey{}, false
		}
		out.season, out.number = season, number
		return out, !out.ids.empty()
	}
	return parsedKey{}, false
}

// target is a Silo item mapped to Watchlo: a movie, a show, or an episode of
// a show by season and episode number.
type target struct {
	kind   string // movie, show, or episode
	ids    ids    // the movie's or show's IDs
	season int
	number int
}

// targetFromEvent maps an event's media to a Watchlo reference. It falls back
// to the provider item key Watchlo returned earlier when Silo sends no ID.
func targetFromEvent(event *pluginv1.WatchSyncEvent) (target, bool) {
	media := event.GetMedia()
	fromKey, keyOK := parseKey(event.GetProviderItemKey())
	switch media.GetMediaType() {
	case pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE:
		t := target{kind: "movie", ids: idsFromSilo(media.GetExternalIds())}
		if t.ids.empty() && keyOK && fromKey.kind == "movie" {
			t.ids = fromKey.ids
		}
		return t, !t.ids.empty()
	case pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_SERIES:
		t := target{kind: "show", ids: idsFromSilo(media.GetExternalIds())}
		if t.ids.empty() && keyOK && fromKey.kind == "show" {
			t.ids = fromKey.ids
		}
		return t, !t.ids.empty()
	case pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE:
		t := target{
			kind:   "episode",
			ids:    idsFromSilo(media.GetSeriesExternalIds()),
			season: int(media.GetSeasonNumber()),
			number: int(media.GetEpisodeNumber()),
		}
		if (t.ids.empty() || t.number <= 0) && keyOK && fromKey.kind == "episode" {
			t.ids, t.season, t.number = fromKey.ids, fromKey.season, fromKey.number
		}
		return t, !t.ids.empty() && t.number > 0 && t.season >= 0
	}
	return target{}, false
}

// ref is the media reference Watchlo's history, rating, and playback
// endpoints accept.
func (t target) ref() map[string]any {
	ref := map[string]any{"mediaType": t.kind}
	switch t.kind {
	case "movie", "show":
		if t.ids.Watchlo > 0 && !t.ids.external() {
			if t.kind == "movie" {
				ref["movieId"] = t.ids.Watchlo
			} else {
				ref["showId"] = t.ids.Watchlo
			}
		}
		if t.ids.TMDB > 0 {
			ref["tmdbId"] = t.ids.TMDB
		}
		if t.ids.IMDb != "" {
			ref["imdbId"] = t.ids.IMDb
		}
	case "episode":
		if t.ids.Watchlo > 0 && !t.ids.external() {
			ref["showId"] = t.ids.Watchlo
		}
		if t.ids.TMDB > 0 {
			ref["showTmdbId"] = t.ids.TMDB
		}
		if t.ids.IMDb != "" {
			ref["showImdbId"] = t.ids.IMDb
		}
		ref["seasonNumber"] = t.season
		ref["episodeNumber"] = t.number
	}
	return ref
}

// matches reports whether a Watchlo title with these IDs is the target's
// movie or show.
func (t target) matches(other ids) bool {
	return (t.ids.TMDB > 0 && t.ids.TMDB == other.TMDB) ||
		(t.ids.IMDb != "" && strings.EqualFold(t.ids.IMDb, other.IMDb)) ||
		(t.ids.Watchlo > 0 && t.ids.Watchlo == other.Watchlo)
}

func movieMedia(m mediaSummary) *pluginv1.WatchSyncMedia {
	return &pluginv1.WatchSyncMedia{
		MediaType:   pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE,
		Title:       m.Title,
		Year:        int32(m.Year),
		ExternalIds: externalIDs(m.IDs),
	}
}

func showMedia(m mediaSummary) *pluginv1.WatchSyncMedia {
	return &pluginv1.WatchSyncMedia{
		MediaType:   pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_SERIES,
		Title:       m.Title,
		Year:        int32(m.Year),
		ExternalIds: externalIDs(m.IDs),
	}
}

func episodeMedia(show mediaSummary, episode episodeSummary) *pluginv1.WatchSyncMedia {
	return &pluginv1.WatchSyncMedia{
		MediaType:         pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE,
		Title:             episode.Title,
		SeriesTitle:       show.Title,
		SeriesYear:        int32(show.Year),
		SeriesExternalIds: externalIDs(show.IDs),
		SeasonNumber:      int32(episode.Season),
		EpisodeNumber:     int32(episode.Number),
	}
}

func parseInt(value string) int {
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || parsed < 0 {
		return 0
	}
	return parsed
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}
