// Package provider implements the Watchlo watch-sync provider. Each Silo
// profile connects with its own Watchlo API token (Settings → Account → API
// tokens), sent as a bearer token to Watchlo's v1 API.
package provider

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

const (
	capabilityID = "watchlo"

	// ApplyEvents stops starting new work after this long, or sooner when the
	// call's deadline, less syncDeadlineMargin, comes first.
	syncBudget         = 90 * time.Second
	syncDeadlineMargin = 5 * time.Second
)

type Server struct {
	pluginv1.UnimplementedWatchSyncProviderServer
	// baseURL is always https://watchlo.tv; tests point it at a fake server.
	baseURL string
	http    *http.Client
	now     func() time.Time
	sleep   func(context.Context, time.Duration) error
}

func NewServer(httpClient *http.Client) *Server {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultRequestTimeout}
	}
	return &Server{baseURL: defaultBaseURL, http: httpClient, now: time.Now, sleep: sleepContext}
}

type watchloUser struct {
	User struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Name     string `json:"name"`
	} `json:"user"`
}

func (s *Server) ExchangeAPIKey(ctx context.Context, req *pluginv1.WatchSyncExchangeAPIKeyRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	if fault := checkCapability(req.GetCapabilityId()); fault != nil {
		return &pluginv1.WatchSyncCredentialResponse{Fault: fault}, nil
	}
	token := strings.TrimSpace(req.GetApiKey())
	if token == "" {
		return &pluginv1.WatchSyncCredentialResponse{Fault: invalidRequestFault("A Watchlo API token is required")}, nil
	}
	client := s.client(token)
	account, fault := s.account(ctx, client)
	if fault != nil {
		return &pluginv1.WatchSyncCredentialResponse{Fault: fault}, nil
	}
	return &pluginv1.WatchSyncCredentialResponse{
		Credentials: &pluginv1.WatchSyncCredentials{AccessToken: token, TokenType: "Bearer"},
		Account:     account,
	}, nil
}

// RefreshCredentials returns the stored credentials unchanged: Watchlo API
// tokens do not expire.
func (s *Server) RefreshCredentials(_ context.Context, req *pluginv1.WatchSyncRefreshCredentialsRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	if _, fault := s.authenticatedClient(req.GetContext()); fault != nil {
		return &pluginv1.WatchSyncCredentialResponse{Fault: fault}, nil
	}
	credentials := req.GetContext().GetCredentials()
	return &pluginv1.WatchSyncCredentialResponse{
		Credentials: &pluginv1.WatchSyncCredentials{
			AccessToken: credentials.GetAccessToken(),
			TokenType:   credentials.GetTokenType(),
		},
	}, nil
}

func (s *Server) GetAccount(ctx context.Context, req *pluginv1.WatchSyncGetAccountRequest) (*pluginv1.WatchSyncGetAccountResponse, error) {
	client, fault := s.authenticatedClient(req.GetContext())
	if fault != nil {
		return &pluginv1.WatchSyncGetAccountResponse{Fault: fault}, nil
	}
	account, fault := s.account(ctx, client)
	return &pluginv1.WatchSyncGetAccountResponse{Account: account, Fault: fault}, nil
}

func (s *Server) account(ctx context.Context, client *apiClient) (*pluginv1.WatchSyncAccount, *pluginv1.WatchSyncFault) {
	var me watchloUser
	if err := client.get(ctx, "/me", nil, &me); err != nil {
		return nil, faultFor(err)
	}
	if me.User.ID == "" {
		return nil, permanentFault("Watchlo did not return an account for the API token")
	}
	account := &pluginv1.WatchSyncAccount{
		ExternalSubject: me.User.ID,
		Username:        me.User.Username,
		DisplayName:     firstNonEmpty(me.User.Name, me.User.Username),
	}
	return account, nil
}

func (s *Server) ListRemoteState(ctx context.Context, req *pluginv1.WatchSyncListRemoteStateRequest) (*pluginv1.WatchSyncListRemoteStateResponse, error) {
	client, fault := s.authenticatedClient(req.GetContext())
	if fault != nil {
		return listFault(fault), nil
	}
	kinds := req.GetStateKinds()
	kind := pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED
	if len(kinds) > 1 {
		return listFault(invalidRequestFault("Watchlo reads one state family per traversal")), nil
	}
	if len(kinds) == 1 {
		kind = kinds[0]
	}
	switch kind {
	case pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED:
		return s.listWatched(ctx, client, req.GetPageToken()), nil
	case pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_PROGRESS:
		return s.listProgress(ctx, client, req.GetPageToken()), nil
	case pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST:
		return s.listWatchlist(ctx, client, req.GetPageToken()), nil
	case pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_RATING:
		return s.listRatings(ctx, client, req.GetPageToken()), nil
	}
	return listFault(invalidRequestFault("Watchlo does not support the requested state family")), nil
}

// ApplyEvents applies each run of consecutive events that share an operation
// as one group, in order. A connection-wide fault or the time box leaves
// every later event for a retry.
func (s *Server) ApplyEvents(ctx context.Context, req *pluginv1.WatchSyncApplyEventsRequest) (*pluginv1.WatchSyncApplyEventsResponse, error) {
	client, fault := s.authenticatedClient(req.GetContext())
	if fault != nil {
		return &pluginv1.WatchSyncApplyEventsResponse{Fault: fault}, nil
	}
	budget := syncBudget
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)-syncDeadlineMargin)
	}
	run := &applyRun{server: s, client: client, startedAt: s.now(), budget: budget}

	events := req.GetEvents()
	response := &pluginv1.WatchSyncApplyEventsResponse{Results: make([]*pluginv1.WatchSyncApplyResult, 0, len(events))}
	for start := 0; start < len(events); {
		end := start + 1
		for end < len(events) && events[end].GetOperation() == events[start].GetOperation() {
			end++
		}
		group := events[start:end]
		start = end
		if run.stop == nil && run.outOfTime() {
			run.stop = temporaryFault("Watchlo sync time limit reached; the event will be retried")
		}
		if run.stop != nil {
			for _, event := range group {
				response.Results = append(response.Results, resultFromFault(event.GetEventId(), run.stop))
			}
			continue
		}
		results, connectionFault := run.apply(ctx, group)
		if connectionFault != nil {
			if connectionFault.GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED {
				return &pluginv1.WatchSyncApplyEventsResponse{Fault: connectionFault}, nil
			}
			run.stop = connectionFault
		}
		response.Results = append(response.Results, results...)
	}
	return response, nil
}

// applyRun is the state one ApplyEvents call shares across its groups.
type applyRun struct {
	server    *Server
	client    *apiClient
	startedAt time.Time
	budget    time.Duration
	stop      *pluginv1.WatchSyncFault

	// Read at most once per call, when a group needs it.
	watchlist *watchlistResponse
	playback  *playbackResponse
}

func (r *applyRun) outOfTime() bool {
	return r.server.now().Sub(r.startedAt) >= r.budget
}

func (r *applyRun) apply(ctx context.Context, events []*pluginv1.WatchSyncEvent) ([]*pluginv1.WatchSyncApplyResult, *pluginv1.WatchSyncFault) {
	results := newResultSet(events)
	pending := make([]pendingEvent, 0, len(events))
	for _, event := range events {
		if strings.TrimSpace(event.GetEventId()) == "" {
			results.reject(event, "Watch event ID is required")
			continue
		}
		t, ok := targetFromEvent(event)
		if !ok {
			results.reject(event, "Watchlo needs a TMDB or IMDb ID for this title (and season and episode numbers for an episode)")
			continue
		}
		pending = append(pending, pendingEvent{event: event, target: t})
	}
	var fault *pluginv1.WatchSyncFault
	if len(pending) > 0 {
		switch events[0].GetOperation() {
		case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED:
			fault = r.markWatched(ctx, pending, results)
		case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_UNWATCHED:
			fault = r.markUnwatched(ctx, pending, results)
		case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_ADD_TO_WATCHLIST:
			fault = r.addToWatchlist(ctx, pending, results)
		case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_REMOVE_FROM_WATCHLIST:
			fault = r.removeFromWatchlist(ctx, pending, results)
		case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SET_RATING:
			fault = r.writeRatings(ctx, pending, results, false)
		case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_REMOVE_RATING:
			fault = r.writeRatings(ctx, pending, results, true)
		case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_START,
			pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_PAUSE,
			pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP:
			fault = r.scrobble(ctx, pending, results)
		default:
			for _, p := range pending {
				results.reject(p.event, "Watchlo does not support this watch operation")
			}
		}
	}
	if fault != nil {
		results.settleRemaining(fault)
	}
	return results.list(), fault
}

type pendingEvent struct {
	event  *pluginv1.WatchSyncEvent
	target target
}

// resultSet collects one result per event of a group, in event order.
type resultSet struct {
	events  []*pluginv1.WatchSyncEvent
	results map[*pluginv1.WatchSyncEvent]*pluginv1.WatchSyncApplyResult
}

func newResultSet(events []*pluginv1.WatchSyncEvent) *resultSet {
	return &resultSet{events: events, results: make(map[*pluginv1.WatchSyncEvent]*pluginv1.WatchSyncApplyResult, len(events))}
}

// settled reports whether event has an APPLIED or NO_CHANGE result.
func (r *resultSet) settled(event *pluginv1.WatchSyncEvent) bool {
	result, ok := r.results[event]
	if !ok {
		return false
	}
	switch result.GetStatus() {
	case pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE:
		return true
	}
	return false
}

func (r *resultSet) set(event *pluginv1.WatchSyncEvent, status pluginv1.WatchSyncApplyStatus) {
	r.results[event] = &pluginv1.WatchSyncApplyResult{EventId: event.GetEventId(), Status: status}
}

func (r *resultSet) applied(event *pluginv1.WatchSyncEvent) {
	r.set(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED)
}

func (r *resultSet) unchanged(event *pluginv1.WatchSyncEvent) {
	r.set(event, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE)
}

func (r *resultSet) fail(event *pluginv1.WatchSyncEvent, fault *pluginv1.WatchSyncFault) {
	r.results[event] = resultFromFault(event.GetEventId(), fault)
}

func (r *resultSet) reject(event *pluginv1.WatchSyncEvent, message string) {
	r.fail(event, invalidRequestFault(message))
}

func (r *resultSet) settleRemaining(fault *pluginv1.WatchSyncFault) {
	for _, event := range r.events {
		if _, ok := r.results[event]; !ok {
			r.fail(event, fault)
		}
	}
}

func (r *resultSet) list() []*pluginv1.WatchSyncApplyResult {
	r.settleRemaining(temporaryFault("Watchlo did not confirm the event; it will be retried"))
	out := make([]*pluginv1.WatchSyncApplyResult, 0, len(r.events))
	for _, event := range r.events {
		out = append(out, r.results[event])
	}
	return out
}

func (s *Server) authenticatedClient(auth *pluginv1.WatchSyncAuthenticatedContext) (*apiClient, *pluginv1.WatchSyncFault) {
	if fault := checkCapability(auth.GetCapabilityId()); fault != nil {
		return nil, fault
	}
	token := strings.TrimSpace(auth.GetCredentials().GetAccessToken())
	if token == "" {
		return nil, invalidCredentialFault("The Watchlo API token is missing; reconnect Watchlo")
	}
	return s.client(token), nil
}

func (s *Server) client(token string) *apiClient {
	return &apiClient{baseURL: s.baseURL, token: token, http: s.http, now: s.now, sleep: s.sleep}
}

func checkCapability(requested string) *pluginv1.WatchSyncFault {
	if requested != capabilityID {
		return invalidRequestFault("Unknown Watchlo capability")
	}
	return nil
}

func resultFromFault(eventID string, fault *pluginv1.WatchSyncFault) *pluginv1.WatchSyncApplyResult {
	status := pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED
	switch fault.GetCode() {
	case pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
		pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED:
		status = pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY
	}
	return &pluginv1.WatchSyncApplyResult{EventId: eventID, Status: status, Fault: fault}
}

func listFault(fault *pluginv1.WatchSyncFault) *pluginv1.WatchSyncListRemoteStateResponse {
	return &pluginv1.WatchSyncListRemoteStateResponse{Fault: fault}
}

func invalidRequestFault(message string) *pluginv1.WatchSyncFault {
	return &pluginv1.WatchSyncFault{Code: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST, SafeMessage: message}
}

func invalidCredentialFault(message string) *pluginv1.WatchSyncFault {
	return &pluginv1.WatchSyncFault{Code: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL, SafeMessage: message}
}

func permissionDeniedFault(message string) *pluginv1.WatchSyncFault {
	return &pluginv1.WatchSyncFault{Code: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMISSION_DENIED, SafeMessage: message}
}

func temporaryFault(message string) *pluginv1.WatchSyncFault {
	return &pluginv1.WatchSyncFault{Code: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY, SafeMessage: message}
}

func permanentFault(message string) *pluginv1.WatchSyncFault {
	return &pluginv1.WatchSyncFault{Code: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT, SafeMessage: message}
}

func itoa(value int) string { return strconv.Itoa(value) }
