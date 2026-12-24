package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// readPageLimit is the page size of every Watchlo read, the largest Watchlo
// allows. One host page carries one Watchlo page.
const readPageLimit = 1000

const (
	tokenKindWatched = "watched"
	tokenKindRatings = "ratings"

	invalidPageTokenMessage = "Watchlo page token is invalid"
)

// pageToken is the opaque continuation of one traversal. Plugins keep no
// state between calls, so everything the next page needs travels here.
type pageToken struct {
	Kind string `json:"k"`
	Page int    `json:"p"`
	// Watched only: the end of the traversal's time window, fixed on its
	// first page so plays added during the traversal do not shift pages.
	EndAt string `json:"e,omitempty"`
	// Ratings only: movie, then show.
	Type string `json:"t,omitempty"`
}

func decodePageToken(raw, kind string) (pageToken, *pluginv1.WatchSyncFault) {
	if strings.TrimSpace(raw) == "" {
		return pageToken{Kind: kind, Page: 1}, nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return pageToken{}, invalidRequestFault(invalidPageTokenMessage)
	}
	var token pageToken
	if err := json.Unmarshal(decoded, &token); err != nil || token.Kind != kind || token.Page < 1 {
		return pageToken{}, invalidRequestFault(invalidPageTokenMessage)
	}
	return token, nil
}

func encodePageToken(token pageToken) string {
	encoded, _ := json.Marshal(token)
	return base64.RawURLEncoding.EncodeToString(encoded)
}

func timestamp(at *time.Time) *timestamppb.Timestamp {
	if at == nil || at.IsZero() {
		return nil
	}
	return timestamppb.New(*at)
}

// skipped counts items Watchlo returned without an ID Silo can match.
type skipped int

func (s skipped) warnings(what string) []string {
	if s == 0 {
		return nil
	}
	return []string{fmt.Sprintf("Skipped %d %s without a TMDB or IMDb ID", int(s), what)}
}

// listWatched returns one page of play history, one state per play. Every
// traversal reads the whole history, so it is a complete snapshot.
func (s *Server) listWatched(ctx context.Context, client *apiClient, rawToken string) *pluginv1.WatchSyncListRemoteStateResponse {
	token, fault := decodePageToken(rawToken, tokenKindWatched)
	if fault != nil {
		return listFault(fault)
	}
	if token.EndAt == "" {
		token.EndAt = s.now().UTC().Format(time.RFC3339)
	}
	query := url.Values{
		"limit": {itoa(readPageLimit)},
		"page":  {itoa(token.Page)},
		"endAt": {token.EndAt},
	}
	var response historyResponse
	if err := client.get(ctx, "/history", query, &response); err != nil {
		return listFault(faultFor(err))
	}
	out := &pluginv1.WatchSyncListRemoteStateResponse{CompleteSnapshot: true}
	var skip skipped
	for _, entry := range response.History {
		state := &pluginv1.WatchSyncRemoteState{
			Watched: &pluginv1.WatchSyncRemoteWatchedState{PlayCount: 1, LastWatchedAt: timestamp(entry.WatchedAt)},
		}
		switch {
		case entry.MediaType == "movie" && entry.Movie != nil && entry.Movie.IDs.external():
			state.ProviderItemKey = titleKey("movie", entry.Movie.IDs)
			state.Media = movieMedia(*entry.Movie)
		case entry.MediaType == "episode" && entry.Show != nil && entry.Episode != nil && entry.Show.IDs.external():
			state.ProviderItemKey = episodeKey(entry.Show.IDs, entry.Episode.Season, entry.Episode.Number)
			state.Media = episodeMedia(*entry.Show, *entry.Episode)
		default:
			skip++
			continue
		}
		out.Items = append(out.Items, state)
	}
	out.Warnings = skip.warnings("plays")
	if token.Page < response.Pagination.TotalPages && len(response.History) > 0 {
		token.Page++
		out.NextPageToken = encodePageToken(token)
	}
	return out
}

// listProgress returns every resume point in one page: Watchlo lists them in
// one unpaginated response.
func (s *Server) listProgress(ctx context.Context, client *apiClient, rawToken string) *pluginv1.WatchSyncListRemoteStateResponse {
	if strings.TrimSpace(rawToken) != "" {
		return listFault(invalidRequestFault(invalidPageTokenMessage))
	}
	var response playbackResponse
	if err := client.get(ctx, "/playback", nil, &response); err != nil {
		return listFault(faultFor(err))
	}
	out := &pluginv1.WatchSyncListRemoteStateResponse{CompleteSnapshot: true}
	now := s.now().UTC()
	var skip skipped
	for _, entry := range response.Playback {
		if entry.DurationMs <= 0 || entry.Progress < 0 {
			continue
		}
		pausedAt := now
		if entry.UpdatedAt != nil && !entry.UpdatedAt.IsZero() {
			pausedAt = *entry.UpdatedAt
		}
		state := &pluginv1.WatchSyncRemoteState{
			Progress: &pluginv1.WatchSyncRemoteProgressState{
				// Silo reads resume progress in [0, 100).
				ProgressPercent: min(entry.Progress, 99.9),
				PausedAt:        timestamppb.New(pausedAt),
			},
		}
		switch {
		case entry.Movie != nil && entry.Movie.IDs.external():
			state.ProviderItemKey = titleKey("movie", entry.Movie.IDs)
			state.Media = movieMedia(*entry.Movie)
		case entry.Show != nil && entry.Episode != nil && entry.Show.IDs.external():
			state.ProviderItemKey = episodeKey(entry.Show.IDs, entry.Episode.Season, entry.Episode.Number)
			state.Media = episodeMedia(*entry.Show, *entry.Episode)
		default:
			skip++
			continue
		}
		out.Items = append(out.Items, state)
	}
	out.Warnings = skip.warnings("resume points")
	return out
}

// listWatchlist returns the movies and series of the Watchlo watchlist in its
// order, in one page.
func (s *Server) listWatchlist(ctx context.Context, client *apiClient, rawToken string) *pluginv1.WatchSyncListRemoteStateResponse {
	if strings.TrimSpace(rawToken) != "" {
		return listFault(invalidRequestFault(invalidPageTokenMessage))
	}
	var response watchlistResponse
	if err := client.get(ctx, "/lists/watchlist/items", nil, &response); err != nil {
		return listFault(faultFor(err))
	}
	out := &pluginv1.WatchSyncListRemoteStateResponse{CompleteSnapshot: true}
	var skip skipped
	for _, item := range response.Items {
		if item.MediaType != "movie" && item.MediaType != "show" {
			// Watchlo watchlists can also hold seasons and episodes, which
			// Silo's watchlist does not.
			continue
		}
		titleIDs := item.titleIDs()
		if !titleIDs.external() {
			skip++
			continue
		}
		summary := mediaSummary{Title: item.Title, Year: item.Year, IDs: titleIDs}
		state := &pluginv1.WatchSyncRemoteState{
			ProviderItemKey: titleKey(item.MediaType, titleIDs),
			Watchlist:       &pluginv1.WatchSyncRemoteListState{ListedAt: timestamp(item.NotedAt)},
		}
		if item.MediaType == "movie" {
			state.Media = movieMedia(summary)
		} else {
			state.Media = showMedia(summary)
		}
		out.Items = append(out.Items, state)
	}
	out.Warnings = skip.warnings("watchlist items")
	return out
}

type ratingEntry struct {
	ID        int           `json:"id"`
	MediaType string        `json:"mediaType"`
	Rating    int           `json:"rating"`
	RatedAt   *time.Time    `json:"ratedAt"`
	Movie     *mediaSummary `json:"movie"`
	Show      *mediaSummary `json:"show"`
}

type ratingsResponse struct {
	Ratings    []ratingEntry `json:"ratings"`
	Pagination pagination    `json:"pagination"`
}

// listRatings returns movie ratings, then series ratings. Every traversal
// reads all of them, so it is a complete snapshot.
func (s *Server) listRatings(ctx context.Context, client *apiClient, rawToken string) *pluginv1.WatchSyncListRemoteStateResponse {
	token, fault := decodePageToken(rawToken, tokenKindRatings)
	if fault != nil {
		return listFault(fault)
	}
	if token.Type == "" {
		token.Type = "movie"
	}
	if token.Type != "movie" && token.Type != "show" {
		return listFault(invalidRequestFault(invalidPageTokenMessage))
	}
	query := url.Values{"type": {token.Type}, "limit": {itoa(readPageLimit)}, "page": {itoa(token.Page)}}
	var response ratingsResponse
	if err := client.get(ctx, "/ratings", query, &response); err != nil {
		return listFault(faultFor(err))
	}
	out := &pluginv1.WatchSyncListRemoteStateResponse{CompleteSnapshot: true}
	var skip skipped
	for _, entry := range response.Ratings {
		if entry.Rating < 1 || entry.Rating > 10 {
			continue
		}
		state := &pluginv1.WatchSyncRemoteState{
			Rating: &pluginv1.WatchSyncRemoteRatingState{Rating: int32(entry.Rating), RatedAt: timestamp(entry.RatedAt)},
		}
		switch {
		case entry.MediaType == "movie" && entry.Movie != nil && entry.Movie.IDs.external():
			state.ProviderItemKey = titleKey("movie", entry.Movie.IDs)
			state.Media = movieMedia(*entry.Movie)
		case entry.MediaType == "show" && entry.Show != nil && entry.Show.IDs.external():
			state.ProviderItemKey = titleKey("show", entry.Show.IDs)
			state.Media = showMedia(*entry.Show)
		default:
			skip++
			continue
		}
		out.Items = append(out.Items, state)
	}
	out.Warnings = skip.warnings("ratings")
	switch {
	case token.Page < response.Pagination.TotalPages && len(response.Ratings) > 0:
		token.Page++
		out.NextPageToken = encodePageToken(token)
	case token.Type == "movie":
		out.NextPageToken = encodePageToken(pageToken{Kind: tokenKindRatings, Page: 1, Type: "show"})
	}
	return out
}
