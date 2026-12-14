package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/dector/gust/internal/assets"
	"github.com/dector/gust/internal/comments"
	"github.com/dector/gust/internal/config"
	"github.com/dector/gust/internal/coordinator"
	"github.com/dector/gust/internal/logger"
	"github.com/dector/gust/internal/protocol"
)

// Server is Gust's development HTTP proxy.
type Server struct {
	server     *http.Server
	listener   net.Listener
	log        *logger.Logger
	hub        *BrowserHub
	appPort    int
	proxyPort  int
	closeOnce  sync.Once
	acquireApp func(context.Context) (func(), error)
	appRoutes  *appRoutes

	statusMu        sync.RWMutex
	statusProvider  func(context.Context) (coordinator.Status, error)
	comments        *comments.Store
	commentsEnabled bool
	soundsEnabled   bool
	selfDev         bool
	// commentAnchorsLegacy disables the value-based comment anchors. Off by
	// default so improved anchoring is the normal behaviour.
	commentAnchorsLegacy bool
	// commentAnchorsTextLegacy keeps broad partial-text matching instead of the
	// tighter hint-based resolver. Off by default.
	commentAnchorsTextLegacy bool
	bootID                   string
}

// BrowserHub tracks browser websocket clients and their latest status.
type BrowserHub struct {
	mu      sync.Mutex
	clients map[*browserClient]struct{}
	latest  browserMessage
	debug   bool
}

type browserClient struct {
	mu   sync.Mutex
	conn *websocket.Conn
}

type browserMessage struct {
	Type    string `json:"type"`
	Version int    `json:"version,omitempty"`
	Message string `json:"message,omitempty"`
	Enabled *bool  `json:"enabled,omitempty"`
	At      int64  `json:"at,omitempty"`
	BootID  string `json:"bootId,omitempty"`
}

// browserInfo is the JSON payload served by /__gust/info.
type browserInfo struct {
	Status     string `json:"status"`
	PID        int    `json:"pid"`
	Version    int    `json:"version"`
	AutoReload string `json:"autoReload"`
	Trigger    string `json:"trigger"`
	ReadyMS    int64  `json:"readyMs"`
	Notice     string `json:"notice,omitempty"`
}

// BrowserReady records a ready browser state and broadcasts reload to clients.
func (h *BrowserHub) BrowserReady(version int) {
	if h == nil {
		return
	}
	at := time.Now().UnixMilli()
	h.broadcast(browserMessage{Type: "reload", Version: version, At: at}, browserMessage{Type: "ready", Version: version, At: at})
}

// ToggleDebug toggles browser debug outlines, broadcasts the new state, and returns it.
func (h *BrowserHub) ToggleDebug() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	h.debug = !h.debug
	enabled := h.debug
	clients := make([]*browserClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.Unlock()

	data, _ := json.Marshal(browserMessage{Type: "debug", Enabled: &enabled})
	for _, c := range clients {
		if err := c.write(data); err != nil {
			h.remove(c)
			_ = c.conn.Close(websocket.StatusGoingAway, "write failed")
		}
	}
	return enabled
}

// BrowserError records and broadcasts a browser error banner message.
func (h *BrowserHub) BrowserError(message string) {
	if h == nil || message == "" {
		return
	}
	msg := browserMessage{Type: "error", Message: message}
	h.broadcast(msg, msg)
}

// BrowserNotice records and broadcasts a low-severity message shown in the
// floating panel only, without the error banner.
func (h *BrowserHub) BrowserNotice(message string) {
	if h == nil || message == "" {
		return
	}
	msg := browserMessage{Type: "notice", Message: message}
	h.broadcast(msg, msg)
}

func (h *BrowserHub) currentVersion() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.latest.Version
}

func (h *BrowserHub) broadcast(send browserMessage, latest browserMessage) {
	h.mu.Lock()
	h.latest = latest
	clients := make([]*browserClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.Unlock()

	data, _ := json.Marshal(send)
	for _, c := range clients {
		if err := c.write(data); err != nil {
			h.remove(c)
			_ = c.conn.Close(websocket.StatusGoingAway, "write failed")
		}
	}
}

func (h *BrowserHub) add(conn *websocket.Conn) (*browserClient, browserMessage, bool) {
	client := &browserClient{conn: conn}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clients[client] = struct{}{}
	return client, h.latest, h.debug
}

func (h *BrowserHub) remove(c *browserClient) {
	h.mu.Lock()
	delete(h.clients, c)
	h.mu.Unlock()
}

func (h *BrowserHub) close() {
	if h == nil {
		return
	}
	h.mu.Lock()
	clients := make([]*browserClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.clients = map[*browserClient]struct{}{}
	h.mu.Unlock()
	for _, c := range clients {
		_ = c.conn.Close(websocket.StatusGoingAway, "proxy closed")
	}
}

func (c *browserClient) write(data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return c.conn.Write(ctx, websocket.MessageText, data)
}

// Start binds and starts the proxy when proxy mode is enabled. An optional
// app gate tracks requests and waits for a sleeping app to wake up.
func Start(ctx context.Context, cfg config.Config, log *logger.Logger, appGate ...func(context.Context) (func(), error)) (*Server, error) {
	if !cfg.ProxyEnabled {
		return nil, nil
	}

	addr := fmt.Sprintf("127.0.0.1:%d", cfg.ProxyPort)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("start proxy on %s: %w", addr, err)
	}

	target, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", cfg.AppPort))
	if err != nil {
		_ = ln.Close()
		return nil, err
	}

	s := &Server{listener: ln, log: log, hub: &BrowserHub{clients: map[*browserClient]struct{}{}}, appPort: cfg.AppPort, proxyPort: cfg.ProxyPort, commentsEnabled: cfg.CommentsEnabled, soundsEnabled: cfg.SoundsEnabled, selfDev: cfg.SelfDev, commentAnchorsLegacy: cfg.CommentAnchorsLegacy, commentAnchorsTextLegacy: cfg.CommentAnchorsTextLegacy, bootID: rand.Text()}
	if cfg.GreenBlue {
		s.appRoutes = &appRoutes{current: newAppRoute(cfg.AppPort, 0)}
	}
	if cfg.SleepAfter > 0 && len(appGate) > 0 {
		s.acquireApp = appGate[0]
	}
	s.server = &http.Server{
		Addr:    addr,
		Handler: s.handler(target),
	}

	go func() {
		<-ctx.Done()
		_ = s.Close()
	}()
	go func() {
		if err := s.server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			if log != nil {
				log.Printf("proxy stopped: %v", err)
			}
		}
	}()

	return s, nil
}

// BrowserHub returns the browser websocket notification hub.
func (s *Server) BrowserHub() *BrowserHub {
	if s == nil {
		return nil
	}
	return s.hub
}

// SetStatusProvider configures the source for /__gust/status responses.
// SetCommentStore connects the shared in-memory comment store to browser endpoints.
func (s *Server) SetCommentStore(store *comments.Store) {
	if s != nil {
		s.comments = store
	}
}

// SetCommentsEnabled controls the browser comments UI and API.
func (s *Server) SetCommentsEnabled(enabled bool) {
	if s != nil {
		s.commentsEnabled = enabled
	}
}

// SetSoundsEnabled controls the ambient sounds UI and asset endpoint.
func (s *Server) SetSoundsEnabled(enabled bool) {
	if s != nil {
		s.soundsEnabled = enabled
	}
}

func (s *Server) SetStatusProvider(provider func(context.Context) (coordinator.Status, error)) {
	if s == nil {
		return
	}
	s.statusMu.Lock()
	s.statusProvider = provider
	s.statusMu.Unlock()
}

// Close stops the proxy server.
func (s *Server) Close() error {
	if s == nil || s.server == nil {
		return nil
	}
	var err error
	s.closeOnce.Do(func() {
		s.hub.close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err = s.server.Shutdown(ctx)
	})
	return err
}

func (s *Server) handler(target *url.URL) http.Handler {
	rp := httputil.NewSingleHostReverseProxy(target)
	director := rp.Director
	rp.Director = func(r *http.Request) {
		director(r)
		if route, ok := r.Context().Value(appRouteKey{}).(appRouteBinding); ok {
			r.URL.Host = net.JoinHostPort("127.0.0.1", strconv.Itoa(route.port))
		}
		r.Header.Del("Accept-Encoding")
	}
	rp.Transport = retryTransport{
		base:     proxyTransport(),
		timeout:  config.ProxyRetryTimeout,
		interval: config.ProxyRetryInterval,
	}
	rp.ModifyResponse = func(resp *http.Response) error {
		version, port := s.hub.currentVersion(), s.appPort
		if resp.Request != nil {
			if route, ok := resp.Request.Context().Value(appRouteKey{}).(appRouteBinding); ok {
				version, port = route.version, route.port
			}
		}
		return injectHTMLResponse(resp, version, port, s.log, s.commentsEnabled, s.selfDev, s.soundsEnabled, !s.commentAnchorsLegacy, !s.commentAnchorsTextLegacy)
	}
	rp.FlushInterval = -1
	rp.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if s.log != nil {
			s.log.Verbosef("proxy request failed: %v", err)
		}
		if r.Context().Err() == nil && !errors.Is(err, context.Canceled) && (s.appRoutes == nil || s.appRoutes.isCurrent(r)) {
			s.hub.BrowserError("proxy cannot reach app")
		}
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/__gust/ws" {
			s.serveWebSocket(w, r)
			return
		}
		if r.URL.Path == "/__gust/status" {
			s.serveStatus(w, r)
			return
		}
		if r.URL.Path == "/__gust/info" {
			s.serveInfo(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/__gust/sounds/") {
			if !s.soundsEnabled {
				http.NotFound(w, r)
				return
			}
			s.serveSound(w, r)
			return
		}
		if r.URL.Path == "/__gust/comments" {
			if !s.commentsEnabled {
				http.NotFound(w, r)
				return
			}
			s.serveComments(w, r)
			return
		}
		commentID := strings.TrimPrefix(r.URL.Path, "/__gust/comments/")
		if strings.HasPrefix(r.URL.Path, "/__gust/comments/") && commentActionID(r.URL.Path, "batch") != "" {
			if !s.commentsEnabled {
				http.NotFound(w, r)
				return
			}
			s.serveCommentBatch(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/__gust/comments/") && commentActionID(r.URL.Path, "reply") != "" {
			if !s.commentsEnabled {
				http.NotFound(w, r)
				return
			}
			s.serveCommentReply(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/__gust/comments/") && commentActionID(r.URL.Path, "reattach") != "" {
			if !s.commentsEnabled {
				http.NotFound(w, r)
				return
			}
			s.serveCommentReattach(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/__gust/comments/") && commentActionID(r.URL.Path, "resolve") != "" {
			if !s.commentsEnabled {
				http.NotFound(w, r)
				return
			}
			s.serveCommentResolve(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/__gust/comments/") && len(commentID) == 32 && strings.Trim(commentID, "0123456789abcdef") == "" {
			if !s.commentsEnabled {
				http.NotFound(w, r)
				return
			}
			s.serveCommentDelete(w, r)
			return
		}
		if r.URL.Path == "/__gust/comments/submit" {
			if !s.commentsEnabled {
				http.NotFound(w, r)
				return
			}
			s.serveCommentSubmit(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/__gust/") {
			http.NotFound(w, r)
			return
		}
		if s.acquireApp != nil {
			ctx, cancel := context.WithTimeout(r.Context(), config.WakeTimeout)
			release, err := s.acquireApp(ctx)
			cancel()
			if err != nil {
				if r.Context().Err() == nil {
					if s.log != nil {
						s.log.Verbosef("waiting for app: %v", err)
					}
					http.Error(w, "app unavailable", http.StatusServiceUnavailable)
				}
				return
			}
			defer release()
		}
		if err := prepareBodyForRetry(r); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if s.appRoutes != nil {
			var release func()
			r, release = s.appRoutes.bind(r)
			defer release()
		}
		rp.ServeHTTP(&flushNoLengthWriter{ResponseWriter: w}, r)
	})
}

func (s *Server) serveStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.statusMu.RLock()
	provider := s.statusProvider
	s.statusMu.RUnlock()
	if provider == nil {
		http.Error(w, "status unavailable", http.StatusServiceUnavailable)
		return
	}
	status, err := provider(r.Context())
	if err != nil {
		http.Error(w, "status unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(status.Process)
}

func (s *Server) serveInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.statusMu.RLock()
	provider := s.statusProvider
	s.statusMu.RUnlock()
	if provider == nil {
		http.Error(w, "status unavailable", http.StatusServiceUnavailable)
		return
	}
	status, err := provider(r.Context())
	if err != nil {
		http.Error(w, "status unavailable", http.StatusServiceUnavailable)
		return
	}
	autoReload := protocol.AutoReloadActive
	if status.AutoReloadDisabled {
		autoReload = protocol.AutoReloadDisabled
	} else if status.AutoReloadPaused {
		autoReload = protocol.AutoReloadPaused
	}
	info := browserInfo{
		Status:     string(status.State),
		PID:        status.PID,
		Version:    status.Version,
		AutoReload: autoReload,
		Trigger:    string(status.LastTrigger),
		ReadyMS:    status.LastReadyIn.Milliseconds(),
		Notice:     status.BrowserNotice,
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(info)
}

// serveSound serves an embedded ambient sound with a hash-based ETag so
// browsers can cache it indefinitely until the asset content changes.
func (s *Server) serveSound(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/__gust/sounds/")
	name = strings.TrimSuffix(name, ".ogg")
	sound, data, ok := assets.Lookup(name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "audio/ogg")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("ETag", `"`+sound.Hash+`"`)
	http.ServeContent(w, r, name+".ogg", time.Time{}, bytes.NewReader(data))
}

var (
	soundMapOnce sync.Once
	soundMapJS   string
)

// soundMap returns the JavaScript object mapping sound names to cache-busted URLs.
func soundMap() string {
	soundMapOnce.Do(func() {
		urls := make(map[string]string, len(assets.Sounds()))
		for _, sound := range assets.Sounds() {
			urls[sound.Name] = "/__gust/sounds/" + sound.Name + ".ogg?v=" + sound.Hash
		}
		encoded, _ := json.Marshal(urls)
		soundMapJS = string(encoded)
	})
	return soundMapJS
}

func (s *Server) serveWebSocket(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		if s.log != nil {
			s.log.Verbosef("browser websocket accept failed: %v", err)
		}
		return
	}
	client, latest, debug := s.hub.add(conn)
	defer func() {
		s.hub.remove(client)
		_ = conn.Close(websocket.StatusNormalClosure, "closed")
	}()
	boot, _ := json.Marshal(browserMessage{Type: "boot", BootID: s.bootID})
	_ = client.write(boot)
	if latest.Type != "" {
		data, _ := json.Marshal(latest)
		_ = client.write(data)
	}
	data, _ := json.Marshal(browserMessage{Type: "debug", Enabled: &debug})
	_ = client.write(data)
	for {
		_, _, err := conn.Read(r.Context())
		if err != nil {
			return
		}
	}
}

func proxyTransport() http.RoundTripper {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return http.DefaultTransport
	}
	clone := base.Clone()
	clone.DisableCompression = true
	return clone
}

func prepareBodyForRetry(r *http.Request) error {
	if r.Body == nil || r.Body == http.NoBody || r.GetBody != nil {
		return nil
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	r.ContentLength = int64(len(body))
	return nil
}

const flushNoLengthHeader = "X-Gust-Flush-No-Length"

func reloadScript(version, appPort int, options ...bool) string {
	commentsOn := true
	if len(options) > 0 {
		commentsOn = options[0]
	}
	selfDev := len(options) > 1 && options[1]
	soundsOn := len(options) > 2 && options[2]
	// Value-based comment anchors are enabled by default; callers pass false
	// only when the legacy positional selectors are requested.
	commentAnchorV2 := true
	if len(options) > 3 {
		commentAnchorV2 = options[3]
	}
	// Hint-based matching is enabled by default; callers pass false to keep the
	// earlier broad partial-text matching.
	commentAnchorHints := true
	if len(options) > 4 {
		commentAnchorHints = options[4]
	}
	return fmt.Sprintf(`<script id="__gust_reload">(function(){
let lastVersion = %d;
let retry = 250;
let socket;
function banner(){
  let el = document.getElementById("__gust_error");
  if (!el) {
    el = document.createElement("div");
    el.id = "__gust_error";
    el.setAttribute("role", "alert");
    el.style.cssText = "position:fixed;top:0;left:0;right:0;z-index:2147483646;background:#222427;color:#e8eaed;border-bottom:1px solid #ef4444;border-left:3px solid #ef4444;padding:7px 40px 7px 12px;box-shadow:0 6px 18px #0006;font:12px/1.5 system-ui,sans-serif;text-align:left;white-space:pre-wrap;overflow-wrap:anywhere;box-sizing:border-box;max-height:25vh;overflow:auto";
    document.documentElement.appendChild(el);
  }
  return el;
}
function showError(message){ banner().textContent = message || "Gust error"; }
function hideError(){ const el = document.getElementById("__gust_error"); if (el) el.remove(); }
let connected = false;
let connectionAttempted = false;
let bootID = "";
let restartPending = false;
let refreshPending = false;
let failing = false;
let gustIcon;
let gustWidget;
let gustPanel;
let gustBubble;
let gustToolbox;
let gustToolboxPanel;
let toolboxOpen = false;
let pinned = false;
let hovering = false;
let reloadedAt = 0;
let gustInfo = null;
let gustProcess = null;
let infoTimer = null;
let commentUI = null;
let commentToolbar = null;
let commentBubble = null;
let commentUnreadBadge = null;
let commentPageCount = null;
let batchSendButton = null;
let windButton = null;
let windEnabled = false;
let windTimer = null;
let windFrame = null;
let windOverlay = null;
let soundButton = null;
let soundIcon = null;
let soundEnabled = false;
let soundRevealed = false;
let rainAudio = null;
let thunderAudio = null;
let thunderTimer = null;
let soundUnlockArmed = false;
const windMotion = window.matchMedia("(prefers-reduced-motion: reduce)");
let selecting = false;
let batchMode = false;
let oneShotComment = false;
let commentShortcutStartedAt = null;
let hoverPath = [];
let selectedIndex = 0;
let highlighted = null;
let selectedElement = null;
let selectedPoint = null;
let gustSelection = false;
let editorAnchor = null;
let editorOpen = false;
let commentState = [];
let reattachId = null;
const lastPinPoints = new Map();
let commentRefreshTimer = null;
let submittingComments = false;
let pinOverlay = null;
let pinSizeObserver = typeof ResizeObserver !== "undefined" ? new ResizeObserver(schedulePinReposition) : null;
let commentPopover = null;
let popoverCommentId = null;
let popoverAnchor = null;
let popoverParts = null;
let popoverRenderKey = "";
let popoverDeletePending = false;
let popoverActionError = "";
let popoverDeleteToken = 0;
let commentFetchGeneration = 0;
let popoverReplyDraft = "";
let popoverReplyId = null;
let popoverReplyPending = false;
let popoverResolvePending = false;
let pathFrame = 0;
const gustMarkSvg='<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 256 256" fill="none" aria-hidden="true"><path d="M128,192c3.39,9.15,13.67,16,24,16a24,24,0,0,0,0-48H40" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="16"/><path d="M96,64c3.39-9.15,13.67-16,24-16a24,24,0,0,1,0,48H24" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="16"/><path d="M184,96c3.39-9.15,13.67-16,24-16a24,24,0,0,1,0,48H32" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="16"/></svg>';
const commentIconSvg='<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M2.992 16.342a2 2 0 0 1 .094 1.167l-1.065 3.29a1 1 0 0 0 1.236 1.168l3.413-.998a2 2 0 0 1 1.099.092 10 10 0 1 0-4.777-4.719"/><path d="M8 12h.01"/><path d="M12 12h.01"/><path d="M16 12h.01"/></svg>';
const commentAddIconSvg='<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M2.992 16.342a2 2 0 0 1 .094 1.167l-1.065 3.29a1 1 0 0 0 1.236 1.168l3.413-.998a2 2 0 0 1 1.099.092 10 10 0 1 0-4.777-4.719"/><path d="M12 9v6"/><path d="M9 12h6"/></svg>';
const commentTargetIconSvg='<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 256 256"><rect width="256" height="256" fill="none"/><line x1="128" y1="128" x2="224" y2="32" fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="16"/><path d="M195.88,60.12a95.88,95.88,0,1,0,18.77,26.49" fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="16"/><path d="M161.94,94.06a48,48,0,1,0,14,31.2" fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="16"/></svg>';
const commentOtherURLIconSvg='<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 256 256"><rect width="256" height="256" fill="none"/><path d="M141.38,64.68l11-11a46.62,46.62,0,0,1,65.94,0h0a46.62,46.62,0,0,1,0,65.94L193.94,144,183.6,154.34a46.63,46.63,0,0,1-66-.05h0A46.48,46.48,0,0,1,104,120.06" fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="16"/><path d="M114.62,191.32l-11,11a46.63,46.63,0,0,1-66-.05h0a46.63,46.63,0,0,1,.06-65.89L72.4,101.66a46.62,46.62,0,0,1,65.94,0h0A46.45,46.45,0,0,1,152,135.94" fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="16"/></svg>'; 
// The cursor hotspot is the bubble's lower-left tail, where the click lands.
const commentCursor="url('data:image/svg+xml,"+encodeURIComponent(commentIconSvg.replace("currentColor","#f59e0b"))+"') 2 21, pointer";
const batchCursor="url('data:image/svg+xml,"+encodeURIComponent(commentIconSvg.replace("currentColor","#3b82f6"))+"') 2 21, pointer";
const gustAppPort = %d;
const selfDev = %t;
const commentAnchorV2 = %t;
const commentAnchorHints = %t;
const soundsOn = %t;
const soundAssets = %s;
const soundOnSvg='<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 256 256" aria-hidden="true"><rect width="256" height="256" fill="none"/><path d="M80,168H32a8,8,0,0,1-8-8V96a8,8,0,0,1,8-8H80l72-56V224Z" fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="16"/><line x1="80" y1="88" x2="80" y2="168" fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="16"/><path d="M192,106.85a32,32,0,0,1,0,42.3" fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="16"/><path d="M221.67,80a72,72,0,0,1,0,96" fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="16"/></svg>';
const soundOffSvg='<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 256 256" aria-hidden="true"><rect width="256" height="256" fill="none"/><line x1="200" y1="104" x2="200" y2="152" fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="16"/><line x1="232" y1="88" x2="232" y2="168" fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="16"/><line x1="56" y1="40" x2="216" y2="216" fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="16"/><polyline points="120.15 62.99 160 32 160 106.83" fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="16"/><path d="M160,154.4V224L88,168H40a8,8,0,0,1-8-8V96a8,8,0,0,1,8-8H99.64" fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="16"/></svg>';
function ago(ms){
  if (!ms) return "unknown";
  const s = Math.max(0, Math.floor((Date.now() - ms) / 1000));
  if (s < 60) return s + "s ago";
  const m = Math.floor(s / 60);
  if (m < 60) return m + "m ago";
  const h = Math.floor(m / 60);
  if (h < 24) return h + "h ago";
  return Math.floor(h / 24) + "d ago";
}
function applyIconState(){ if (!gustIcon) return; gustIcon.classList.toggle("__gust_icon_online", connected && !failing); gustIcon.classList.toggle("__gust_icon_offline", !connected && connectionAttempted); gustIcon.classList.toggle("__gust_icon_failing", connected && failing); if (gustWidget) gustWidget.classList.toggle("__gust_wide", failing); }
function panelRow(label, value){ return '<div class="__gust_row"><span class="__gust_label">' + label + '</span><span>' + value + '</span></div>'; }
function logSection(name, text){ return '<details class="__gust_log" data-name="' + name + '"><summary>' + name + '</summary><pre><code>' + esc(text) + '</code></pre></details>'; }
function taskGroup(title, notice, exit){
  let html = '<div class="__gust_group"><div class="__gust_group_title">' + esc(title) + '</div>';
  html += '<div class="__gust_notice">' + esc(notice) + '</div>';
  const logs = exit && exit.logs;
  if (logs && logs.stdout) html += logSection("stdout", logs.stdout);
  if (logs && logs.stderr) html += logSection("stderr", logs.stderr);
  return html + '</div>';
}
function esc(s){ return String(s).replace(/[&<>"]/g, function(c){ return {"&":"&amp;","<":"&lt;",">":"&gt;","\"":"&quot;"}[c]; }); }
function statusColor(state){
  if (state === "running") return "#22c55e";
  if (state === "restarting") return "#f59e0b";
  if (state === "stopped") return "#ef4444";
  return "#6b7280";
}
function renderPanel(){
  if (!gustPanel) return;
  const openLogs = {};
  gustPanel.querySelectorAll("details[data-name]").forEach(function(d){ openLogs[d.getAttribute("data-name")] = d.open; });
  let html = '<div class="__gust_panel_header"><strong>Gust</strong><span>Development</span></div>';
  if (gustInfo) {
    const state = gustInfo.status || "unknown";
    html += panelRow("Status", '<span class="__gust_dot" style="background:' + statusColor(state) + '"></span>' + state);
    html += panelRow("Auto-reload", gustInfo.autoReload || "unknown");
  }
  html += panelRow("Reloaded", ago(reloadedAt));
  if (gustInfo) {
    html += panelRow("Trigger", gustInfo.trigger || "—");
    html += panelRow("Version", String(gustInfo.version || 0));
    html += panelRow("Ready In", gustInfo.readyMs ? gustInfo.readyMs + "ms" : "—");
  }
  html += panelRow("Proxying", "127.0.0.1:" + gustAppPort);
  if (gustInfo && gustInfo.notice) {
    html += taskGroup("Before task", gustInfo.notice, gustProcess && gustProcess.lastExit);
  }
  gustPanel.innerHTML = html;
  gustPanel.querySelectorAll("details[data-name]").forEach(function(d){ if (openLogs[d.getAttribute("data-name")]) d.open = true; });
  if (commentToolbar) gustPanel.appendChild(commentToolbar);
}
function refreshInfo(){
  fetch("/__gust/info", {cache: "no-store"}).then(function(r){ return r.ok ? r.json() : null; }).then(function(data){
    if (data) gustInfo = data;
    renderPanel();
  }).catch(function(){ renderPanel(); });
  fetch("/__gust/status", {cache: "no-store"}).then(function(r){ return r.ok ? r.json() : null; }).then(function(data){
    gustProcess = data;
    renderPanel();
  }).catch(function(){});
}
function startInfo(){
  if (infoTimer) return;
  refreshInfo();
  infoTimer = setInterval(refreshInfo, 1000);
}
function stopInfo(){
  if (!infoTimer) return;
  clearInterval(infoTimer);
  infoTimer = null;
}
function syncPanel(){
  if (!gustWidget) return;
  if (gustIcon) gustIcon.classList.toggle("__gust_pinned", pinned);
  if (pinned || hovering) {
    gustWidget.classList.add("__gust_open");
    startInfo();
    renderPanel();
    return;
  }
  gustWidget.classList.remove("__gust_open");
  stopInfo();
}
/* Every node Gust injects into the page. One list, two jobs: isGustNode() must
   block these as comment targets, and safeOuterHTML() must strip them from
   captured context. They used to be two hand-typed lists, and #__gust_bubble
   landed in only one of them - so add a node here, never inline. */
const gustNodes = "#__gust_widget,#__gust_bubble,#__gust_comment_bubble,#__gust_comment_unread_badge,#__gust_toolbox,#__gust_toolbox_panel,#__gust_error,[data-gust-overlay]";
function isGustNode(el){ return !!(el && el.closest && el.closest(gustNodes)); }
function isPrivatePanelNode(el){ return !!(el && el.closest && el.closest("details.__gust_log,#__gust_comments [data-comments]")); }
function isSelfDevPanel(el){ return !!(selfDev && el && el.closest && el.closest("#__gust_panel,#__gust_comments") && !isPrivatePanelNode(el)); }
/* Every node of Gust's own UI, private ones included. */
function isGustNodeOrPanel(el){ return isGustNode(el) || isSelfDevPanel(el) || isPrivatePanelNode(el); }
/* Ctrl+click is how you comment on Gust while building Gust, so with Ctrl every
   element on the page is a target - the widget, the toolbar, thread rows, pins,
   the popover, the breadcrumbs, the log. Without Ctrl Gust's own nodes stay
   unselectable and their clicks fall through to the panel. */
function blockedCommentTarget(el, ctrlKey){ return !ctrlKey && isGustNodeOrPanel(el); }
function meaningfulPath(el, ctrlKey){
  if (!el || el.nodeType !== 1 || blockedCommentTarget(el, ctrlKey)) return {path:[], guessedIndex:0};
  let guess = el;
  const interactive = el.closest("button,a,input,textarea,select,[role=button],[role=link]");
  if (interactive && !blockedCommentTarget(interactive, ctrlKey)) guess = interactive;
  else {
    let n = el;
    while (n.parentElement && n.parentElement !== document.body && n.parentElement !== document.documentElement) {
      const p = n.parentElement;
      if (isGustNodeOrPanel(el) && p.id === "__gust_widget") break;
      if (p.children.length > 1 || (p.textContent || "").trim().length > 180) break;
      n = p;
    }
    guess = n;
  }
  const path = [];
  for (let n = el; n && path.length < 12; n = n.parentElement) {
    if (blockedCommentTarget(n, ctrlKey)) break;
    path.push(n);
    if (isGustNodeOrPanel(el) && (n.id === "__gust_panel" || n.id === "__gust_comments")) break;
  }
  return {path:path, guessedIndex:Math.max(0,path.indexOf(guess))};
}
function setHighlight(el){
  if (highlighted) highlighted.classList.remove("__gust_highlight");
  highlighted = el;
  if (highlighted) highlighted.classList.add("__gust_highlight");
}
function elementSnippet(el){
  if(!el||el.nodeType!==1)return "";
  let text="";
  if(el.matches&&el.matches("input,textarea,select")){
    if(el.type!=="password")text=el.value||"";
    if(!text)text=el.getAttribute("aria-label")||el.getAttribute("placeholder")||el.getAttribute("name")||"";
  }else{
    text=el.getAttribute("aria-label")||el.getAttribute("alt")||el.innerText||el.textContent||"";
  }
  const normalized=String(text).replace(/\s+/g," ").trim();
  return normalized.length>120?normalized.slice(0,119)+"…":normalized;
}
function fullAncestry(el){
  const chain=[];
  for(let n=el;n&&n.nodeType===1;n=n.parentElement){chain.unshift(n);if(n===document.documentElement)break;}
  return chain;
}
function renderPath(){
  pathFrame=0;if(!commentUI)return;
  const crumbs=document.getElementById("__gust_selected_path");if(!crumbs)return;
  const target=currentTargetEl();
  if(!target||!target.isConnected){crumbs.hidden=true;crumbs.replaceChildren();return;}
  const chain=fullAncestry(target);if(!chain.length)return;
  const tag=target.tagName.toLowerCase();
  const label=target.matches("html,head,body")?"":elementSnippet(target);
  const ancestors=chain.slice(0,-1).map(function(el){return el.tagName.toLowerCase();});
  const trail=document.createElement("div");trail.className="__gust_path_trail";
  const addPart=function(name,className){
    if(trail.childNodes.length){const separator=document.createElement("span");separator.className="__gust_path_separator";separator.setAttribute("aria-hidden","true");separator.textContent="›";trail.appendChild(separator);}
    const part=document.createElement("span");part.className=className;part.textContent=name;trail.appendChild(part);
  };
  ancestors.forEach(function(name){addPart(name,"__gust_path_ancestor");});
  addPart(tag,"__gust_path_current");
  crumbs.replaceChildren(trail);
  if(label){const description=document.createElement("span");description.className="__gust_path_description";description.textContent=label;crumbs.appendChild(description);}
  crumbs.title=ancestors.concat([tag]).join(" > ")+(label?' — "'+label+'"':"");
  crumbs.hidden=false;
}
function scheduleRenderPath(){if(pathFrame)return;pathFrame=requestAnimationFrame(renderPath);}
function parseLocator(c){ try { return JSON.parse(c.locator); } catch (_) { return null; } }
function commentSelector(c){const locator=parseLocator(c);return locator&&locator.selector||"(selector unavailable)";}
/* Value-based anchors (behind commentAnchorV2). A list that re-renders and
   reorders must not re-bind a thread to whatever now sits at the old position,
   so the saved locator carries identity hints and resolution is hint-driven:
   a unique id or stable attribute, then an exact text hit among the saved
   parent's same-tag children, then the positional selector as a last resort.
   Two equally plausible text hits are ambiguous: the anchor is treated as
   missing so the UI offers Reattach instead of silently guessing. */
const ANCHOR_TEXT_MAX = 160;
const ANCHOR_SCOPE_MAX = 200;
const ANCHOR_AMBIGUOUS = { ambiguous: true };
function cssAttr(v){ return String(v).replace(/\\/g,"\\\\").replace(/"/g,"\\\""); }
function anchorText(el){
  if(!el)return "";
  let text="";
  if(el.matches&&el.matches("input,textarea,select")){
    /* Form values are not anchor material: they change, and persisted locators
       already redact them. Fall back to stable labelling attributes. */
    text=el.getAttribute("aria-label")||el.getAttribute("placeholder")||el.getAttribute("name")||"";
  }else{
    text=el.getAttribute("aria-label")||el.getAttribute("alt")||el.innerText||el.textContent||"";
  }
  return String(text).replace(/\s+/g," ").trim();
}
/* One normalized, length-bounded key for both capture and resolution, so a long
   element cannot compare its full text against a saved truncated prefix. */
function anchorTextKey(el){ return anchorText(el).replace(/\s+/g," ").toLowerCase().slice(0,ANCHOR_TEXT_MAX); }
/* The pre-change capture/compare text: innerText first, then aria-label. Kept
   byte-for-byte so locators saved by older builds, and new locators captured
   while value anchors are off, read and compare exactly as they always did. */
function legacyAnchorText(el){
  if(!el)return "";
  return (el.innerText||el.getAttribute("aria-label")||"").trim().replace(/\s+/g," ");
}
function normalizeAnchorText(v){ return String(v==null?"":v).replace(/\s+/g," ").trim().toLowerCase().slice(0,ANCHOR_TEXT_MAX); }
/* Exact text scores 1, containment is scaled by how much of the longer text it
   covers, and anything else is the Dice coefficient over character bigrams.
   Blank text on either side never scores. Broad mode only. */
function textScore(want, got){
  if(!want||!got)return 0;
  if(want===got)return 1;
  const shorter=want.length<=got.length?want:got, longer=want.length<=got.length?got:want;
  if(longer.indexOf(shorter)>=0)return 0.8+0.2*(shorter.length/longer.length);
  const bigrams=function(s){const set=new Set();for(let i=0;i+1<s.length;i++)set.add(s.slice(i,i+2));return set;};
  const a=bigrams(want), b=bigrams(got);
  if(!a.size||!b.size)return 0;
  let common=0; a.forEach(function(g){if(b.has(g))common++;});
  return (2*common)/(a.size+b.size);
}
/* Strip :nth-of-type(...) only at selector-grammar level. A blind regex also
   rewrites attribute values such as [aria-label="row:nth-of-type(1)"], which
   corrupts the broadened scope. Track [] depth and quotes instead. */
function stripNthOfType(selector){
  let out="", i=0, bracket=0, quote="";
  while(i<selector.length){
    const ch=selector.charAt(i);
    if(quote){ out+=ch; if(ch===quote&&selector.charAt(i-1)!=="\\")quote=""; i++; continue; }
    if(ch==='"'||ch==="'"){ quote=ch; out+=ch; i++; continue; }
    if(ch==='['){ bracket++; out+=ch; i++; continue; }
    if(ch===']'){ if(bracket>0)bracket--; out+=ch; i++; continue; }
    if(bracket===0&&selector.indexOf(":nth-of-type(",i)===i){
      const close=selector.indexOf(")",i);
      if(close>i){ i=close+1; continue; }
    }
    out+=ch; i++;
  }
  return out;
}
/* A saved scope is untrusted: reject page-wide or crafted selectors before
   asking the DOM to evaluate them, then cap how many nodes broad mode inspects. */
function safeAnchorScope(selector){
  if(!selector)return false;
  const s=String(selector).trim();
  if(!s||s.length>300)return false;
  const low=s.toLowerCase().replace(/\s+/g," ");
  if(low==="*"||low==="html"||low==="body"||low===":root"||low==="html *"||low==="body *")return false;
  if(low.indexOf(",")>=0&&low.split(",").length>8)return false;
  return true;
}
/* The broadened selector a broad-mode text anchor compares against: the saved
   selector with its positional :nth-of-type parts removed. Empty when there is
   nothing to broaden or the candidate set is too big to reason about. */
function similarScope(selector){
  if(!selector)return "";
  const broad=stripNthOfType(selector);
  if(broad===selector||!safeAnchorScope(broad))return "";
  let nodes; try{nodes=document.querySelectorAll(broad);}catch(_){return "";}
  if(!nodes||nodes.length<2||nodes.length>ANCHOR_SCOPE_MAX)return "";
  return broad;
}
function uniqueTaggedMatch(selector, l){
  if(!selector)return null;
  let matches; try{matches=document.querySelectorAll(selector);}catch(_){return null;}
  if(!matches||matches.length!==1)return null;
  const el=matches[0];
  if(!el||el.nodeType!==1)return null;
  if(l&&l.tag&&el.tagName.toLowerCase()!==l.tag)return null;
  if(blockedCommentTarget(el,l&&l.gust))return null;
  return el;
}
/* Resolve a saved parent hint to a single node. "body" is the only scope that
   safeAnchorScope rejects but that is still a precise, stable parent, so it is
   accepted explicitly; every other scope must resolve to exactly one node. */
function anchorParentNode(selector){
  if(!selector)return null;
  if(selector==="body")return document.body;
  if(!safeAnchorScope(selector))return null;
  return uniqueTaggedMatch(selector,null);
}
/* Broad-mode text match: the best fuzzy hit among the similar nodes, or null
   when the best score is weak, a tie, or the node belongs to Gust's own UI. A
   null result lets the positional selector decide. */
function textAnchor(l){
  if(!l.scope||!l.text||!safeAnchorScope(l.scope))return null;
  let nodes; try{nodes=document.querySelectorAll(l.scope);}catch(_){return null;}
  if(!nodes||!nodes.length||nodes.length>ANCHOR_SCOPE_MAX)return null;
  const want=normalizeAnchorText(l.text);
  if(!want)return null;
  let best=null, bestScore=0, secondScore=0;
  for(const node of nodes){
    if(!node||node.nodeType!==1)continue;
    if(node.tagName.toLowerCase()!==l.tag)continue;
    if(blockedCommentTarget(node,l.gust))continue;
    const score=textScore(want,anchorTextKey(node));
    if(score>bestScore){secondScore=bestScore;bestScore=score;best=node;}
    else if(score>secondScore){secondScore=score;}
  }
  if(!best||bestScore<0.6)return null;
  if(bestScore-secondScore<0.05)return null;
  return best;
}
/* A capture-time selector for the locator's parent: a unique id or stable
   attribute, then a class combination, then a short structural path. The parent
   usually stays put while only its children reorder. */
function uniqueSelfSelector(el){
  if(!el||el.nodeType!==1)return "";
  const tag=el.tagName.toLowerCase();
  if(el.id){const s="#"+cssEscape(el.id);try{if(document.querySelectorAll(s).length===1)return s;}catch(_){}}
  const attrs=["data-id","data-testid","name","aria-label"];
  for(const a of attrs){const v=el.getAttribute&&el.getAttribute(a);if(v===null||v===undefined||v==="")continue;const s=tag+"["+a+'="'+cssAttr(String(v))+'"'+"]";try{if(document.querySelectorAll(s).length===1)return s;}catch(_){}}
  const classes=String((el.getAttribute&&el.getAttribute("class"))||"").split(/\s+/).filter(function(c){return /^[A-Za-z_-][\w-]*$/.test(c);}).slice(0,2);
  if(classes.length){const s=tag+"."+classes.join(".");try{if(document.querySelectorAll(s).length===1)return s;}catch(_){}}
  return "";
}
function anchorUniqueSelector(el){
  if(!el||el.nodeType!==1)return "";
  const self=uniqueSelfSelector(el); if(self)return self;
  let n=el,bits=[];
  while(n&&n.nodeType===1&&n!==document.body&&n!==document.documentElement&&bits.length<5){
    let bit=n.tagName.toLowerCase();
    if(n.parentElement){const same=Array.from(n.parentElement.children).filter(function(x){return x.tagName===n.tagName;});if(same.length>1)bit+=":nth-of-type("+(same.indexOf(n)+1)+")";}
    bits.unshift(bit);
    const s=bits.join(" > ");
    try{if(document.querySelectorAll(s).length===1)return s;}catch(_){}
    n=n.parentElement;
    /* An ancestor id or stable attribute can anchor an otherwise ambiguous
       structural path, which is what lets an unkeyed parent resolve. */
    if(n&&n.nodeType===1&&n!==document.body&&n!==document.documentElement){
      const anchorSelf=uniqueSelfSelector(n);
      if(anchorSelf){const a=anchorSelf+" > "+bits.join(" > ");try{if(document.querySelectorAll(a).length===1)return a;}catch(_){}}
    }
  }
  if(el===document.body)return "body";
  return "";
}
/* The first stable attribute that identifies the element on its own. */
function uniqueAttrHint(el){
  if(!el||el.nodeType!==1)return null;
  const tag=el.tagName.toLowerCase();
  const attrs=["data-id","data-testid","name","aria-label"];
  for(const a of attrs){
    const v=el.getAttribute&&el.getAttribute(a);
    if(v===null||v===undefined||v==="")continue;
    const s=tag+"["+a+'="'+cssAttr(String(v))+'"'+"]";
    try{if(document.querySelectorAll(s).length===1)return {name:a,value:String(v)};}catch(_){}
  }
  return null;
}
/* Hint-mode text match, scoped to the saved parent's same-tag children. A lone
   exact hit wins; 2+ hits is ambiguous and must surface as missing. */
function hintTextAnchor(l){
  if(!l||!l.text||!l.tag)return null;
  const parent=anchorParentNode(l.parent);
  if(!parent)return null;
  const want=normalizeAnchorText(l.text);
  if(!want)return null;
  const tag=l.tag.toLowerCase();
  let best=null,matches=0;
  const children=parent.children?Array.from(parent.children):[];
  for(const node of children){
    if(!node||node.nodeType!==1)continue;
    if(node.tagName.toLowerCase()!==tag)continue;
    if(blockedCommentTarget(node,l.gust))continue;
    const got=anchorTextKey(node);
    if(!got)continue;
    if(got===want||(want.length>=8&&got.indexOf(want)===0)){matches++;if(!best)best=node;}
  }
  if(matches===1)return best;
  if(matches>1)return ANCHOR_AMBIGUOUS;
  return null;
}
/* Per-frame resolution is cached, but only when a MutationObserver can clear
   the cache; without one every call re-resolves so nothing goes stale. */
let anchorResolveCache=new Map();
let anchorCacheObserverReady=false;
function invalidateAnchorResolveCache(){anchorResolveCache=new Map();}
function anchorCacheReady(){
  if(anchorCacheObserverReady)return true;
  if(typeof MutationObserver==="undefined")return false;
  anchorCacheObserverReady=true;
  try{new MutationObserver(invalidateAnchorResolveCache).observe(document.documentElement,{childList:true,subtree:true,characterData:true,attributes:true,attributeFilter:["id","data-id","data-comment-id","data-testid","name","aria-label"]});}
  catch(_){anchorCacheObserverReady=false;}
  return anchorCacheObserverReady;
}
/* A locator is value-based when this build captured it (v2) or when it carries
   any value-anchor field from an earlier revision of this feature. Released
   pre-change locators have none of these keys and keep the legacy text. */
function valueBasedLocator(l){
  if(!l)return false;
  if(l.v2===true)return true;
  if(l.v2===false)return false;
  return ("scope" in l)||("parent" in l)||("id" in l)||("dataId" in l)||("attr" in l);
}
/* Resolution order: id, then data-id, then any unique stable attribute, then a
   same-parent text hint (exact, fail-on-ambiguity), then the saved positional
   selector. A Ctrl comment on Gust's own UI keeps its identity match, because
   its rows and logs re-render under it. */
function resolveCommentElement(c){
  const l=parseLocator(c); if(!l)return null;
  if(l.gust&&l.identity){
    if(!l.selector)return null;
    let matches; try{matches=document.querySelectorAll(l.selector);}catch(_){return null;}
    if(matches.length!==1)return null;
    const el=matches[0]; if(blockedCommentTarget(el,l.gust)||el.tagName.toLowerCase()!==l.tag)return null;
    return gustIdentityOf(el)===l.identity?el:null;
  }
  if(commentAnchorV2){
    const byId=uniqueTaggedMatch(l.id?"#"+cssEscape(l.id):"", l); if(byId)return byId;
    const byDataId=uniqueTaggedMatch(l.dataId?'[data-id="'+cssAttr(l.dataId)+'"]':"", l); if(byDataId)return byDataId;
    const byAttr=uniqueTaggedMatch(l.tag&&l.attr&&l.attr.name?l.tag+"["+l.attr.name+'="'+cssAttr(l.attr.value)+'"'+"]":"", l); if(byAttr)return byAttr;
    if(commentAnchorHints){
      const hint=hintTextAnchor(l);
      if(hint===ANCHOR_AMBIGUOUS)return null;
      if(hint)return hint;
      /* A value-based locator keeps a text hint but its saved parent cannot be
         resolved confidently: a positional selector would silently follow a
         reorder to a different sibling, so treat the anchor as missing. Gust's
         own chrome keeps the positional fallback because its DOM is ours. */
      if(!l.gust&&valueBasedLocator(l)&&l.text&&!anchorParentNode(l.parent))return null;
    }else{
      const byText=textAnchor(l); if(byText)return byText;
    }
  }
  if(!l.selector||l.confidence!=="high"||l.matches!==1)return null;
  let matches; try{matches=document.querySelectorAll(l.selector);}catch(_){return null;}
  if(matches.length!==1)return null;
  const el=matches[0]; if(blockedCommentTarget(el,l.gust)||el.tagName.toLowerCase()!==l.tag)return null;
  if(l.text){
    if(valueBasedLocator(l)){if(anchorTextKey(el).indexOf(normalizeAnchorText(l.text))<0)return null;}
    else if(!legacyAnchorText(el).includes(l.text))return null;
  }
  return el;
}
function matchingElement(c){
  if(!anchorCacheReady())return resolveCommentElement(c);
  const key=(commentAnchorV2?"v":"l")+(commentAnchorHints?"h":"b")+"|"+(c&&c.locator||"");
  if(anchorResolveCache.has(key))return anchorResolveCache.get(key)||null;
  const el=resolveCommentElement(c);
  anchorResolveCache.set(key,el||null);
  return el||null;
}
function ensurePinOverlay(){
  if(pinOverlay&&pinOverlay.isConnected)return pinOverlay;
  pinOverlay=document.createElement("div");pinOverlay.dataset.gustOverlay="";pinOverlay.id="__gust_pin_overlay";
  pinOverlay.style.cssText="position:fixed;inset:0;pointer-events:none;z-index:2147483645;";document.documentElement.appendChild(pinOverlay);return pinOverlay;
}
function missingPinPosition(c){
  const p=lastPinPoints.get(c.id)||parseLocator(c)?.pagePoint;
  if(!p||!Number.isFinite(p.x)||!Number.isFinite(p.y))return null;
  const x=p.x-scrollX,y=p.y-scrollY;
  if(x<0||x>innerWidth||y<0||y>innerHeight)return null;
  return {left:Math.max(0,Math.min(innerWidth-20,x-10)),top:Math.max(0,Math.min(innerHeight-20,y-10))};
}
function pinPosition(c,el){
  const r=el.getBoundingClientRect(),p=parseLocator(c)?.point;
  if(!r.width||!r.height)return null;
  // Older comments without a point keep their original upper-right placement.
  const x=p&&Number.isFinite(p.x)&&p.x>=0&&p.x<=1?r.left+r.width*p.x:r.right;
  const y=p&&Number.isFinite(p.y)&&p.y>=0&&p.y<=1?r.top+r.height*p.y:r.top;
  if(x<0||x>innerWidth||y<0||y>innerHeight)return null;
  return {left:Math.max(0,Math.min(innerWidth-20,x-10)),top:Math.max(0,Math.min(innerHeight-20,y-10))};
}
function repositionPins(){
  if(!pinOverlay||!pinOverlay.isConnected)return;
  Array.from(pinOverlay.children).forEach(function(pin){
    const c=commentState.find(function(x){return x.id===pin.dataset.commentId;});
    const el=c&&c.path===location.pathname&&matchingElement(c);
    const pos=el?pinPosition(c,el):c&&c.path===location.pathname&&missingPinPosition(c);
    pin.classList.toggle("__gust_pin_missing",!el);
    pin.style.display=pos?"":"none";
    if(pos){pin.style.left=pos.left+"px";pin.style.top=pos.top+"px";if(el)lastPinPoints.set(c.id,{x:pos.left+10+scrollX,y:pos.top+10+scrollY});}
  });
  positionCommentPopover();
}
let pinPositionFrame=0;
function schedulePinReposition(){
  if(pinPositionFrame)return;
  pinPositionFrame=requestAnimationFrame(function(){pinPositionFrame=0;repositionPins();});
}
window.addEventListener("scroll",schedulePinReposition,true);
window.addEventListener("resize",schedulePinReposition);
function locateComment(c){
  if(!c)return;
  const el=matchingElement(c);
  if(el){el.scrollIntoView({block:"center",inline:"nearest",behavior:"smooth"});setHighlight(el);setTimeout(function(){if(highlighted===el)setHighlight(null);},1600);}
}
function focusComment(id){
  const row=commentUI&&Array.from(commentUI.querySelectorAll("[data-comment-id]")).find(function(r){return r.dataset.commentId===id;});
  if(row){row.scrollIntoView({block:"nearest"});row.focus();}
  locateComment(commentState.find(function(x){return x.id===id;}));
}
function threadMessages(c){return c&&Array.isArray(c.messages)?c.messages:[];}
function threadNewestMessage(c){const m=threadMessages(c);return m.length?m[m.length-1]:null;}
/* Messages in a thread: the anchor comment plus its replies. This is the number
   the pin draws inside its dot, so it only depends on the thread itself - never
   on which popover is open - and a thread is never an empty-looking 0. */
function threadMessageCount(c){return 1+threadMessages(c).length;}
function threadLastSeen(id){try{const v=parseInt(localStorage.getItem("__gust_thread_seen_"+id),10);return isFinite(v)?v:0;}catch(_){return 0;}}
function markThreadSeen(c){
  if(!c)return;
  const newest=threadNewestMessage(c);
  const at=newest&&Date.parse(newest.createdAt);
  if(!at)return;
  try{localStorage.setItem("__gust_thread_seen_"+c.id,String(at));}catch(_){}
}
function threadUnread(c){
  const newest=threadNewestMessage(c);
  if(!newest||newest.author!=="agent")return false;
  return (Date.parse(newest.createdAt)||0)>threadLastSeen(c.id);
}
function unreadPageThreads(){
  return commentState.filter(function(c){ return c && c.state!=="done" && c.path===location.pathname && threadUnread(c); });
}
function updateUnreadBadge(){
  if(commentPageCount){
    const count=commentState.filter(function(c){return c&&c.path===location.pathname&&c.state!=="done";}).length;
    commentPageCount.textContent=count?String(count):"";commentPageCount.hidden=count===0;
    const label=count+" open comment"+(count===1?"":"s")+" on this page";
    commentPageCount.title=label;commentPageCount.setAttribute("aria-label",label);
  }
  if(!commentUnreadBadge)return;
  const unread=unreadPageThreads(),count=unread.length;
  commentUnreadBadge.textContent=count?String(count):"";
  commentUnreadBadge.hidden=count===0;
  const label=count?(count+" new comment "+(count===1?"thread":"threads")):"No new comment threads";
  commentUnreadBadge.setAttribute("aria-label",label);commentUnreadBadge.title=label;
}
function openFirstUnreadComment(){
  const c=unreadPageThreads()[0];if(!c)return;
  // Keep the floating thread panel open when the first unread thread is already
  // selected; the badge is an action, not a second toggle.
  if(popoverCommentId===c.id&&commentPopover&&!commentPopover.hidden){markThreadSeen(c);updateUnreadBadge();if(commentUI)renderCommentState();else renderCommentPopover();locateComment(c);return;}
  openCommentPopover(c.id);locateComment(c);
}
function popoverAuthorLabel(author){return author==="agent"?"Agent":"You";}
function formatMessageTime(value){
  const at=Date.parse(value);
  if(!at)return "";
  try{return new Date(at).toLocaleString();}catch(_){return "";}
}
function commentStateLabel(state){return {created:"Draft",submitted:"Submitted",seen:"In progress",review:"Review"}[state]||state||"Unknown";}
function renderCommentTarget(container,target){
  const icon=document.createElement("span");icon.className="__gust_popover_path_icon";icon.setAttribute("aria-hidden","true");icon.innerHTML=commentTargetIconSvg;
  const text=document.createElement("span");text.className="__gust_popover_path_text";text.textContent=target||"(selector unavailable)";
  container.replaceChildren(icon,text);
}
function commentPopoverEl(){
  if(commentPopover&&commentPopover.isConnected&&popoverParts&&popoverParts.badge&&popoverParts.badge.isConnected)return commentPopover;
  // A stale node can still be attached, for example when its badge was
  // detached; drop it so the rebuilt panel keeps a single popover id.
  if(commentPopover&&commentPopover.isConnected)commentPopover.remove();
  commentPopover=document.createElement("div");
  commentPopover.id="__gust_comment_popover";
  commentPopover.dataset.gustOverlay="";
  commentPopover.setAttribute("role","dialog");
  commentPopover.setAttribute("aria-label","Comment");
  commentPopover.hidden=true;
  // Build the panel once and reuse the same nodes on every refresh, so a poll
  // cannot rebuild the DOM under the user and drop keyboard focus.
  const head=document.createElement("div");head.className="__gust_popover_head";
  const badge=document.createElement("span");badge.className="__gust_popover_badge";
  const dismiss=document.createElement("button");dismiss.type="button";dismiss.className="__gust_popover_close";dismiss.setAttribute("aria-label","Close comment");dismiss.textContent="\u00d7";
  dismiss.addEventListener("click",closeCommentPopover);
  head.append(badge,dismiss);
  const text=document.createElement("p");text.className="__gust_popover_text";
  const meta=document.createElement("div");meta.className="__gust_popover_meta";
  const path=document.createElement("span");path.className="__gust_popover_path";
  const missing=document.createElement("span");missing.className="__gust_popover_missing";missing.textContent="Not found";missing.hidden=true;
  meta.append(path,missing);
  const replies=document.createElement("div");replies.className="__gust_popover_replies";
  const replybox=document.createElement("div");replybox.className="__gust_popover_replybox";
  const reply=document.createElement("textarea");reply.className="__gust_popover_reply";reply.placeholder="Reply\u2026";reply.maxLength=8192;reply.setAttribute("aria-label","Reply to comment");
  reply.addEventListener("input",function(){popoverReplyId=popoverCommentId;popoverReplyDraft=reply.value;});
  reply.addEventListener("keydown",function(e){if(e.key==="Enter"&&e.ctrlKey&&!e.isComposing){e.preventDefault();sendPopoverReply();}});
  const send=document.createElement("button");send.type="button";send.className="__gust_popover_action __gust_popover_send";send.textContent="Send";
  send.addEventListener("click",sendPopoverReply);
  replybox.append(reply,send);
  const actions=document.createElement("div");actions.className="__gust_popover_actions";
  const locate=document.createElement("button");locate.type="button";locate.className="__gust_popover_action __gust_popover_locate";locate.textContent="Locate";
  locate.addEventListener("click",function(){locateComment(commentState.find(function(x){return x.id===popoverCommentId;}));});
  const reattach=document.createElement("button");reattach.type="button";reattach.className="__gust_popover_action";reattach.textContent="Reattach";
  reattach.addEventListener("click",function(){startReattach(popoverCommentId);});
  const resolve=document.createElement("button");resolve.type="button";resolve.className="__gust_popover_action __gust_popover_resolve";resolve.textContent="Resolve";
  resolve.addEventListener("click",resolvePopoverThread);
  const addToBatch=document.createElement("button");addToBatch.type="button";addToBatch.className="__gust_popover_action";addToBatch.textContent="Add to the batch";
  addToBatch.addEventListener("click",function(){const c=commentState.find(function(x){return x.id===popoverCommentId;});if(!c)return;addToBatch.disabled=true;fetch("/__gust/comments/"+encodeURIComponent(c.id)+"/batch",{method:"POST",headers:{"Content-Type":"application/json"},body:JSON.stringify({inBatch:true})}).then(function(r){return r.json().catch(function(){return {};}).then(function(d){if(!r.ok)throw new Error(d.error&&d.error.message||("Request failed ("+r.status+")"));return d;});}).then(function(){refreshComments();}).catch(function(e){popoverActionError="Could not add to batch: "+e.message;}).finally(function(){addToBatch.disabled=false;renderCommentPopover();});});
  const standaloneSend=document.createElement("button");standaloneSend.type="button";standaloneSend.className="__gust_popover_action";standaloneSend.textContent="Send now";
  standaloneSend.addEventListener("click",function(){const c=commentState.find(function(x){return x.id===popoverCommentId;});if(!c)return;standaloneSend.disabled=true;submitCreatedComment(c.id,null).catch(function(e){popoverActionError="Send failed: "+e.message;}).finally(function(){standaloneSend.disabled=false;renderCommentPopover();});});
  const remove=document.createElement("button");remove.type="button";remove.className="__gust_popover_action __gust_popover_remove";remove.textContent="Remove draft";
  remove.addEventListener("click",removePopoverDraft);
  actions.append(locate,resolve,addToBatch,standaloneSend,remove,reattach);
  const error=document.createElement("p");error.className="__gust_popover_error";error.hidden=true;
  commentPopover.append(head,text,meta,replies,replybox,actions,error);
  popoverParts={badge:badge,dismiss:dismiss,text:text,path:path,missing:missing,replies:replies,replybox:replybox,reply:reply,send:send,actions:actions,locate:locate,reattach:reattach,resolve:resolve,remove:remove,standaloneSend:standaloneSend,addToBatch:addToBatch,error:error};
  document.documentElement.appendChild(commentPopover);
  return commentPopover;
}
// Only the standalone comments list moves, never the status widget or dialogs.
// Compare both candidates against the default, not the current side, so repeated
// scroll/resize/observer updates cannot flip the panel back and forth.
function commentsPanelSide(width,height,viewportWidth,viewportHeight,dialogs){
  const margin=16,bottom=122;
  const top=viewportHeight-bottom-height;
  const right={left:viewportWidth-margin-width,right:viewportWidth-margin,top:top,bottom:viewportHeight-bottom};
  const left={left:margin,right:margin+width,top:top,bottom:right.bottom};
  function overlaps(a,b){return a.left<b.right&&a.right>b.left&&a.top<b.bottom&&a.bottom>b.top;}
  if(!dialogs.some(function(r){return overlaps(right,r);}))return "right";
  if(left.left<0||left.right>viewportWidth-margin||left.top<margin||left.bottom>viewportHeight)return "right";
  return dialogs.some(function(r){return overlaps(left,r);})?"right":"left";
}
function updateCommentsPanelPosition(){
  if(!commentUI||commentUI.hidden)return;
  const editor=document.querySelector("[data-editor]");
  const dialogs=[];
  if(editorOpen&&editor&&!editor.hidden)dialogs.push(editor.getBoundingClientRect());
  if(popoverCommentId&&commentPopover&&!commentPopover.hidden)dialogs.push(commentPopover.getBoundingClientRect());
  const r=commentUI.getBoundingClientRect();
  const side=commentsPanelSide(r.width,r.height,innerWidth,innerHeight,dialogs);
  commentUI.style.left=side==="left"?"16px":"";
  commentUI.style.right=side==="left"?"auto":"";
  // Content, error messages, and manually resized textareas can change sizes
  // without a viewport resize. Observe only these independent comment surfaces.
  if(typeof ResizeObserver!=="undefined"){
    if(!updateCommentsPanelPosition.observer){
      updateCommentsPanelPosition.observer=new ResizeObserver(function(){
        if(editorOpen)updateEditorPosition();
        positionCommentPopover();
        updateCommentsPanelPosition();
      });
      updateCommentsPanelPosition.observed=new WeakSet();
    }
    [commentUI,editor,commentPopover].forEach(function(el){
      if(el&&!updateCommentsPanelPosition.observed.has(el)){
        updateCommentsPanelPosition.observed.add(el);updateCommentsPanelPosition.observer.observe(el);
      }
    });
  }
}
// Keep the connector inside its dialog: closing or removing the dialog also
// hides/removes the pointer, without adding another interactive overlay.
function updateCommentConnector(dialog,point){
  let svg=dialog.__gustConnector;
  if(!point||point.x<0||point.x>innerWidth||point.y<0||point.y>innerHeight){if(svg)svg.style.display="none";return;}
  if(!svg){
    const ns="http://www.w3.org/2000/svg";
    svg=document.createElementNS(ns,"svg");svg.dataset.gustOverlay="";svg.setAttribute("aria-hidden","true");
    svg.style.cssText="position:fixed;left:0;top:0;width:100vw;height:100vh;pointer-events:none;z-index:-1;";
    const line=document.createElementNS(ns,"line");line.setAttribute("stroke","#f9bb71");line.setAttribute("stroke-opacity",".65");line.setAttribute("stroke-width","1.5");line.setAttribute("stroke-linecap","round");
    svg.appendChild(line);dialog.appendChild(svg);dialog.__gustConnector=svg;
  }
  const r=dialog.getBoundingClientRect();
  const x=Math.max(r.left,Math.min(r.right,point.x)),y=Math.max(r.top,Math.min(r.bottom,point.y));
  // If viewport clamping places the dialog over the point, there is no visible
  // gap to connect. Do not draw a misleading pointer through the dialog.
  svg.style.display=x===point.x&&y===point.y?"none":"block";
  const line=svg.firstChild;line.setAttribute("x1",x);line.setAttribute("y1",y);line.setAttribute("x2",point.x);line.setAttribute("y2",point.y);
}
function positionCommentPopover(){
  const pop=commentPopover;if(!pop||pop.hidden)return;
  const width=pop.offsetWidth||300,height=pop.offsetHeight||160,margin=12,gap=12;
  let anchor=popoverAnchor;
  const pin=pinOverlay&&Array.from(pinOverlay.children).find(function(p){return p.dataset.commentId===popoverCommentId;});
  if(pin&&pin.style.display!=="none"){const r=pin.getBoundingClientRect();if(r.width||r.height)anchor={left:r.left,right:r.right,top:r.top,bottom:r.bottom};}
  if(!anchor){updateCommentsPanelPosition();return;}
  let left=anchor.right+gap;
  if(left+width>innerWidth-margin)left=anchor.left-width-gap;
  left=Math.max(margin,Math.min(innerWidth-width-margin,left));
  const top=Math.max(margin,Math.min(innerHeight-height-margin,anchor.top));
  pop.style.left=left+"px";pop.style.top=top+"px";
  popoverAnchor=anchor;
  updateCommentConnector(pop,pin&&pin.style.display!=="none"?{x:(anchor.left+anchor.right)/2,y:(anchor.top+anchor.bottom)/2}:null);
  updateCommentsPanelPosition();
}
function closeCommentPopover(){
  popoverCommentId=null;popoverAnchor=null;popoverRenderKey="";popoverDeletePending=false;popoverActionError="";popoverReplyPending=false;popoverResolvePending=false;popoverDeleteToken++;
  if(commentPopover){commentPopover.hidden=true;}
  updateCommentsPanelPosition();
  flushPendingRefresh();
}
function removePopoverDraft(){
  const c=commentState.find(function(x){return x.id===popoverCommentId;});
  if(!c||popoverDeletePending)return;
  const token=++popoverDeleteToken;
  popoverDeletePending=true;popoverActionError="";
  renderCommentPopover();
  fetch("/__gust/comments/"+encodeURIComponent(c.id),{method:"DELETE"})
    .then(function(r){if(!r.ok)return r.json().catch(function(){return {};}).then(function(data){throw new Error(data.error&&data.error.message||("Request failed ("+r.status+")"));});})
    .then(function(){
      if(token!==popoverDeleteToken)return;
      popoverDeletePending=false;
      // Close now so a failed follow-up refresh cannot leave the deleted draft
      // popover open on screen.
      if(popoverCommentId===c.id)closeCommentPopover();
      refreshComments();
    })
    .catch(function(e){if(token!==popoverDeleteToken)return;popoverDeletePending=false;popoverActionError=e.message;renderCommentPopover();});
}
function sendPopoverReply(){
  const c=commentState.find(function(x){return x.id===popoverCommentId;});
  if(!c||popoverReplyPending)return;
  const text=(popoverReplyDraft||"").trim();
  if(!text){popoverActionError="Enter a reply first.";renderCommentPopover();return;}
  const id=c.id;
  const token=++popoverDeleteToken;
  popoverReplyPending=true;popoverActionError="";
  renderCommentPopover();
  fetch("/__gust/comments/"+encodeURIComponent(id)+"/reply",{method:"POST",headers:{"Content-Type":"application/json"},body:JSON.stringify({text:text})})
    .then(function(r){return r.json().catch(function(){return {};}).then(function(data){if(!r.ok)throw new Error(data.error&&data.error.message||("Request failed ("+r.status+")"));return data;});})
    .then(function(){
      if(token!==popoverDeleteToken){refreshComments();return;}
      popoverReplyPending=false;
      // Only clear the draft when the popover is still on the thread we sent
      // to and the textarea still holds exactly what we sent, so text typed
      // during the POST and other threads' drafts are never clobbered.
      if(popoverCommentId===id&&(popoverReplyDraft||"").trim()===text){
        popoverReplyDraft="";
        popoverReplyId=id;
        if(popoverParts&&popoverParts.reply)popoverParts.reply.value="";
      }
      popoverRenderKey="";
      renderCommentPopover();
      refreshComments();
    })
    .catch(function(e){if(token!==popoverDeleteToken)return;popoverReplyPending=false;popoverActionError=e.message;renderCommentPopover();});
}
function resolvePopoverThread(){
  const c=commentState.find(function(x){return x.id===popoverCommentId;});
  if(!c||popoverResolvePending)return;
  const id=c.id;
  const token=++popoverDeleteToken;
  popoverResolvePending=true;popoverActionError="";
  renderCommentPopover();
  fetch("/__gust/comments/"+encodeURIComponent(id)+"/resolve",{method:"POST"})
    .then(function(r){return r.json().catch(function(){return {};}).then(function(data){if(!r.ok)throw new Error(data.error&&data.error.message||("Request failed ("+r.status+")"));return data;});})
    .then(function(){if(token!==popoverDeleteToken){refreshComments();return;}popoverResolvePending=false;if(popoverCommentId===id)closeCommentPopover();refreshComments();})
    .catch(function(e){if(token!==popoverDeleteToken)return;popoverResolvePending=false;popoverActionError=e.message;renderCommentPopover();});
}
function renderPopoverReplies(c){
  const parts=popoverParts;if(!parts||!parts.replies)return;
  const box=parts.replies;box.replaceChildren();
  const messages=threadMessages(c);
  if(!messages.length){
    const empty=document.createElement("div");empty.className="__gust_popover_no_replies";empty.textContent="No replies yet.";box.appendChild(empty);return;
  }
  messages.forEach(function(m){
    const item=document.createElement("div");item.className="__gust_popover_reply_item";
    const head=document.createElement("div");head.className="__gust_popover_reply_head";
    const author=document.createElement("span");author.className="__gust_popover_reply_author __gust_popover_reply_author_"+m.author;author.textContent=popoverAuthorLabel(m.author);
    const time=document.createElement("span");time.className="__gust_popover_reply_time";time.textContent=formatMessageTime(m.createdAt);
    head.append(author,time);
    const body=document.createElement("div");body.className="__gust_popover_reply_text";body.textContent=(m.text||"").trim()||"(empty reply)";
    item.append(head,body);box.appendChild(item);
  });
}
function renderCommentPopover(){
  if(!popoverCommentId)return;
  const c=commentState.find(function(x){return x.id===popoverCommentId;});
  if(!c||c.state==="done"||c.path!==location.pathname){closeCommentPopover();return;}
  const pop=commentPopoverEl();
  pop.hidden=false;
  const onPage=c.path===location.pathname;
  const found=onPage&&!!matchingElement(c);
  const key=[c.id,c.state,c.text||"",c.path||"/",c.locator||"",onPage,found,popoverDeletePending,popoverReplyPending,popoverResolvePending,popoverActionError,popoverReplyDraft,JSON.stringify(c.messages||[])].join("\u0000");
  // Skip repainting when nothing the panel shows has changed; this is what keeps
  // focus, scroll, and in-flight Reply/Resolve/Remove state stable across polls.
  // The pin may still have moved, so keep the (cheap) position in sync.
  if(key===popoverRenderKey){positionCommentPopover();return;}
  popoverRenderKey=key;
  const parts=popoverParts;
  parts.badge.className="__gust_popover_badge __gust_popover_badge_"+c.state;
  parts.badge.textContent=commentStateLabel(c.state);
  parts.text.textContent=(c.text||"").trim()||"(empty comment)";
  renderCommentTarget(parts.path,commentSelector(c));parts.path.title=commentSelector(c);
  parts.missing.hidden=!(onPage&&!found);
  parts.locate.hidden=!found;
  parts.reattach.hidden=found;
  parts.remove.hidden=c.state!=="created";
  parts.standaloneSend.hidden=c.state!=="created"||!!c.inBatch;
  parts.addToBatch.hidden=c.state!=="created"||!!c.inBatch||!commentState.some(function(x){return x.state==="created"&&x.inBatch;});
  parts.remove.disabled=popoverDeletePending;
  parts.remove.textContent=popoverDeletePending?"Removing\u2026":"Remove draft";
  parts.resolve.hidden=c.state==="created";
  parts.resolve.disabled=popoverResolvePending;
  parts.resolve.textContent=popoverResolvePending?"Resolving\u2026":"Resolve";
  parts.send.disabled=popoverReplyPending;
  parts.send.textContent=popoverReplyPending?"Sending\u2026":"Send";
  renderPopoverReplies(c);
  if(parts.reply.value!==popoverReplyDraft)parts.reply.value=popoverReplyDraft;
  parts.error.hidden=!popoverActionError;
  parts.error.textContent=popoverActionError||"";
  positionCommentPopover();
}
function openCommentPopover(id){
  if(!commentState.some(function(c){return c.id===id&&c.path===location.pathname;}))return;
  if(popoverCommentId===id&&commentPopover&&!commentPopover.hidden){closeCommentPopover();return;}
  const pin=pinOverlay&&Array.from(pinOverlay.children).find(function(p){return p.dataset.commentId===id;});
  if(pin&&pin.style.display!=="none"){const r=pin.getBoundingClientRect();popoverAnchor={left:r.left,right:r.right,top:r.top,bottom:r.bottom};}
  if(popoverReplyId!==id){popoverReplyId=id;popoverReplyDraft="";}
  markThreadSeen(commentState.find(function(x){return x.id===id;}));
  popoverCommentId=id;popoverRenderKey="";popoverDeletePending=false;popoverActionError="";popoverReplyPending=false;popoverResolvePending=false;popoverDeleteToken++;
  // Re-render the panel so the unread dot/pin class clears immediately.
  if(commentUI)renderCommentState();else renderCommentPopover();
}
function newCommentRequestID(){
  if(!window.crypto||!window.crypto.getRandomValues)throw new Error("Secure random IDs are unavailable; cannot safely save this comment.");
  const bytes=new Uint8Array(16);window.crypto.getRandomValues(bytes);return Array.from(bytes,function(b){return b.toString(16).padStart(2,"0");}).join("");
}
function submitCreatedComment(id,result,knownState){
  if(knownState&&knownState!=="created")return Promise.resolve();
  const current=commentState.find(function(c){return c.id===id;});if(current&&current.state!=="created")return Promise.resolve();
  return fetch("/__gust/comments/submit?id="+encodeURIComponent(id),{method:"POST",headers:{"Content-Type":"application/json"},body:"{}"})
    .then(function(r){return r.json().catch(function(){return {};}).then(function(data){if(!r.ok){const failure=new Error(data.error&&data.error.message||("Request failed ("+r.status+")"));if(r.status!==409)throw failure;return fetch("/__gust/comments",{cache:"no-store"}).then(function(list){if(!list.ok)throw failure;return list.json();}).then(function(comments){const current=Array.isArray(comments)&&comments.find(function(c){return c.id===id;});if(current&&current.state!=="created")return current;throw failure;});}return data;});})
    .then(function(){if(result)result.textContent="Comment submitted.";refreshComments();});
}
function batchMembers(){return commentState.filter(function(c){return c.state==="created"&&c.inBatch;});}
function sendCommentBatch(){
  if(submittingComments||!batchMembers().length)return;
  submittingComments=true;const button=batchSendButton;if(button)button.disabled=true;
  const result=commentUI&&commentUI.querySelector("[data-submit-result]");if(result)result.textContent="Sending batch…";
  fetch("/__gust/comments/submit?batch=1",{method:"POST",headers:{"Content-Type":"application/json"},body:"{}"})
    .then(function(r){return r.json().catch(function(){return {};}).then(function(data){if(!r.ok)throw new Error(data.error&&data.error.message||("Request failed ("+r.status+")"));return data;});})
    .then(function(){if(result)result.textContent="Batch submitted.";refreshComments();})
    .catch(function(e){if(result)result.textContent="Could not confirm batch send: "+e.message+" — refreshing comment status.";refreshComments();})
    .finally(function(){submittingComments=false;renderCommentState();});
}
function renderCommentState(){
  if(!commentUI)return;
  updateUnreadBadge();
  const list=commentUI.querySelector("[data-comments]"); if(!list)return;list.replaceChildren();
  const active=commentState.filter(c=>c.state!=="done");
  const created=active.filter(c=>c.state==="created").length;

  const batchCount=batchMembers().length,batchSend=batchSendButton;
  if(batchSend){batchSend.hidden=batchCount===0;batchSend.disabled=submittingComments;batchSend.textContent=batchCount+" comments in draft · Send";}
  commentUI.querySelector("[data-comment-count]").textContent=active.length?String(active.length):"";
  const finished=commentState.length-active.length;
  const ordered=[],targetById=new Map(),groups=[],batchGroups=new Map();
  active.slice().reverse().forEach(function(c){
    let group;
    if(c.batchId){group=batchGroups.get(c.batchId);if(!group){group={batchId:c.batchId,comments:[]};batchGroups.set(c.batchId,group);groups.push(group);}}
    else {group={batchId:"",comments:[]};groups.push(group);}
    group.comments.push(c);ordered.push(c);
  });
  groups.forEach(function(group){
    let target;
    if(group.batchId){
      const members=commentState.filter(function(x){return x.batchId===group.batchId;});
      const ready=members.filter(function(x){return x.state==="review"||x.state==="done";}).length;
      const section=document.createElement("section");section.className="__gust_batch_group";
      const heading=document.createElement("div");heading.className="__gust_batch_group_title";heading.textContent=ready+" of "+members.length+" ready for review";
      const threads=document.createElement("div");threads.className="__gust_batch_group_threads";section.append(heading,threads);list.appendChild(section);target=threads;
    } else {target=document.createElement("div");target.className="__gust_comment_unit";list.appendChild(target);}
    group.comments.forEach(function(c){targetById.set(c.id,target);});
  });
  ordered.forEach(function(c){
    const row=document.createElement("div");row.className="__gust_comment_item";row.dataset.commentId=c.id;row.tabIndex=-1;
    const open=document.createElement("button");open.type="button";open.className="__gust_comment_row __gust_comment_row_"+c.state;
    const body=document.createElement("span");body.className="__gust_comment_text";body.textContent=(c.text||"").replace(/\s+/g," ").trim()||"(empty comment)";open.appendChild(body);
    const stateLabel={created:"Draft",submitted:"Submitted",seen:"In progress",review:"Review"}[c.state]||c.state||"Unknown";
    const onPage=c.path===location.pathname;
    const locationFound=onPage&&!!matchingElement(c);
    const meta=document.createElement("span");meta.className="__gust_comment_meta";
    if(threadUnread(c)){const unread=document.createElement("span");unread.className="__gust_comment_unread";unread.title="Unread reply";unread.setAttribute("aria-label","Unread reply");meta.appendChild(unread);}
    const badge=document.createElement("span");badge.className="__gust_comment_badge __gust_comment_badge_"+c.state;badge.textContent=stateLabel;
    if(c.state==="seen"){const spinner=document.createElement("span");spinner.className="__gust_comment_spinner";spinner.setAttribute("aria-hidden","true");meta.appendChild(spinner);}
    meta.appendChild(badge);
    if(c.state==="created"&&c.inBatch){const batch=document.createElement("span");batch.className="__gust_comment_batch_pill";batch.textContent="Batch";batch.title="Included in batch";meta.appendChild(batch);}
    const path=document.createElement("span");path.className="__gust_comment_path";
    if(onPage){path.textContent=commentSelector(c);path.title=commentSelector(c);}
    else {path.classList.add("__gust_comment_other_url");const icon=document.createElement("span");icon.className="__gust_comment_url_icon";icon.setAttribute("aria-hidden","true");icon.innerHTML=commentOtherURLIconSvg;path.append(icon,document.createTextNode("Another URL: "+(c.path||"/")));path.title="Another URL: "+(c.path||"/");}
    meta.appendChild(path);
    if(onPage&&!locationFound){const missing=document.createElement("span");missing.className="__gust_comment_missing";missing.textContent="Not found";meta.appendChild(missing);}
    open.title=onPage?(locationFound?"Show on page":"Location not found on this page"):"Comment on another page";
    open.appendChild(meta);
    open.addEventListener("click",function(e){
      e.stopPropagation();focusComment(c.id);
      const r=open.getBoundingClientRect();popoverAnchor={left:r.left,right:r.right,top:r.top,bottom:r.bottom};
      openCommentPopover(c.id);
    });row.appendChild(open);
    if(c.state==="created"){
      const remove=document.createElement("button");remove.type="button";remove.className="__gust_remove_draft";remove.textContent="×";remove.title="Remove draft";remove.setAttribute("aria-label","Remove draft");
      remove.addEventListener("click",function(){
        remove.disabled=true;
        fetch("/__gust/comments/"+encodeURIComponent(c.id),{method:"DELETE"})
          .then(function(r){if(!r.ok)return r.json().catch(function(){return {};}).then(function(data){throw new Error(data.error&&data.error.message||("Request failed ("+r.status+")"));});})
          .then(function(){refreshComments();})
          .catch(function(e){commentUI.querySelector("[data-poll-error]").textContent="Could not remove draft: "+e.message;remove.disabled=false;});
      });row.appendChild(remove);
    }
    targetById.get(c.id).appendChild(row);
  });
  if(!active.length){const empty=document.createElement("div");empty.className="__gust_comments_empty";empty.textContent="No open comments yet.";list.appendChild(empty);}
  if(finished){const summary=document.createElement("div");summary.className="__gust_done_summary";summary.textContent=finished+" finished";list.appendChild(summary);}
  const overlay=ensurePinOverlay();overlay.replaceChildren();if(pinSizeObserver)pinSizeObserver.disconnect();
  commentState.filter(c=>c.path===location.pathname&&(c.state==="created"||c.state==="submitted"||c.state==="seen"||c.state==="review")).forEach(function(c){
    const el=matchingElement(c);const pos=el?pinPosition(c,el):missingPinPosition(c);
    if(el&&pos){lastPinPoints.set(c.id,{x:pos.left+10+(typeof scrollX==="number"?scrollX:0),y:pos.top+10+(typeof scrollY==="number"?scrollY:0)});}
    if(el&&pinSizeObserver)pinSizeObserver.observe(el);
    if(!pos)return;
    const unread=threadUnread(c);
    // The message count is drawn inside the dot, so it is already there with the
    // popover closed. It counts the thread and its replies only, so opening or
    // closing a popover can never change it.
    const count=threadMessageCount(c),msgs=count+" message"+(count===1?"":"s");
    const pin=document.createElement("button");pin.type="button";pin.dataset.commentId=c.id;pin.className="__gust_pin __gust_pin_"+c.state+(unread?" __gust_pin_unread":"")+(c.state==="created"&&c.inBatch?" __gust_pin_batch":"")+(el?"":" __gust_pin_missing");pin.title=(el?"":"Approximate former location — ")+(unread?"Unread ":"")+c.state+" comment — "+msgs+(c.state==="created"&&c.inBatch?" — Included in batch":"")+" — click to inspect";pin.setAttribute("aria-label",(el?"":"Missing anchor, approximate former location, ")+(unread?"Unread ":"")+c.state+" comment, "+msgs+(c.state==="created"&&c.inBatch?", Included in batch":""));
    pin.style.cssText="position:fixed;left:"+(pos?pos.left:0)+"px;top:"+(pos?pos.top:0)+"px;pointer-events:auto;";pin.style.display=pos?"":"none";
    const dot=document.createElement("span");dot.className="__gust_pin_count";dot.setAttribute("aria-hidden","true");
    const number=document.createElement("span");number.className="__gust_pin_number";number.textContent=String(count);
    dot.appendChild(number);pin.appendChild(dot);
    pin.addEventListener("click",function(e){e.preventDefault();e.stopPropagation();openCommentPopover(c.id);});overlay.appendChild(pin);
  });
  updateCommentsPanelPosition();
  renderCommentPopover();
}
function refreshComments(){
  const generation=++commentFetchGeneration;
  fetch("/__gust/comments",{cache:"no-store"}).then(function(r){if(!r.ok)throw new Error("Could not refresh comments ("+r.status+")");return r.json();}).then(function(data){if(!Array.isArray(data))throw new Error("Invalid comments response");if(generation!==commentFetchGeneration)return;commentState=data;commentUI.querySelector("[data-poll-error]").textContent="";renderCommentState();}).catch(function(e){if(generation!==commentFetchGeneration)return;if(commentUI){commentUI.querySelector("[data-poll-error]").textContent="Comment sync failed: "+e.message;}});
}
function startCommentRefresh(){if(!commentUI||commentRefreshTimer)return;refreshComments();commentRefreshTimer=setInterval(refreshComments,3000);}
function updateEditorPosition(){
  if(!commentUI||!editorOpen||!editorAnchor)return;
  const editor=document.querySelector("[data-editor]");
  if(!editor)return;
  // Store selection as element-relative coordinates so scrolling (including a
  // nested scroller) and resizing keep the editor tied to the selected point.
  if(selectedElement&&selectedElement.isConnected&&selectedPoint){
    const r=selectedElement.getBoundingClientRect();
    editorAnchor={x:r.left+r.width*selectedPoint.x,y:r.top+r.height*selectedPoint.y};
  }
  const width=editor.offsetWidth||Math.min(320,innerWidth-24),height=editor.offsetHeight||160;
  const margin=12, gap=12;
  let left=editorAnchor.x+gap;
  if(left+width>innerWidth-margin)left=editorAnchor.x-width-gap;
  let top=editorAnchor.y+gap;
  if(top+height>innerHeight-margin)top=editorAnchor.y-height-gap;
  editor.style.left=Math.max(margin,Math.min(innerWidth-width-margin,left))+"px";
  editor.style.top=Math.max(margin,Math.min(innerHeight-height-margin,top))+"px";
  updateCommentConnector(editor,selectedElement&&selectedElement.isConnected?editorAnchor:null);
  updateCommentsPanelPosition();
}
function currentTargetEl(){return editorOpen?selectedElement:(selecting&&hoverPath.length?hoverPath[selectedIndex]:null);}
function requestRefresh(){
  refreshPending=true;
  flushPendingRefresh();
}
function flushPendingRefresh(){
  // Only dialogs block navigation; persistent element-selection mode does not.
  if(!refreshPending||editorOpen||popoverCommentId)return;
  refreshPending=false;
  location.reload();
}
function updateCommentUI(){
  flushPendingRefresh();
  if(!commentUI)return;
  document.documentElement.classList.toggle("__gust_selecting",selecting);
  document.documentElement.classList.toggle("__gust_batch_mode",batchMode);
  if(!selecting)document.documentElement.classList.remove("__gust_ctrl");
  const active=selecting||editorOpen,label=active?"Exit comment mode":"Add comment",toggleTitle=active?(selfDev?"Exit comment mode (Ctrl+click selects any element, Gust's own UI included)":"Exit comment mode"):(selfDev?"Add comment (Ctrl+click selects any element, Gust's own UI included)":"Add comment");gustWidget.classList.toggle("__gust_commenting",active);gustWidget.classList.toggle("__gust_batch",batchMode);[commentBubble].forEach(function(t){if(!t)return;t.setAttribute("aria-pressed",String(active));t.setAttribute("aria-label",label);t.title=toggleTitle;});const modeTitle=commentToolbar.querySelector("[data-mode-title]");if(modeTitle){modeTitle.hidden=!active;modeTitle.textContent=batchMode?"Batch comment mode":"Comment Mode";}const auto=commentUI.querySelector("[data-autosubmit-label]");if(auto)auto.hidden=!active||batchMode;
  const editor=commentUI.querySelector("[data-editor]")||document.querySelector("[data-editor]");if(editor){const exclude=editor.querySelector("[data-exclude-label]");if(exclude)exclude.hidden=!active||!batchMode||!!reattachId;const batchSave=editor.querySelector("[data-save-draft]");if(batchSave)batchSave.hidden=!batchMode||!!reattachId;const sendNow=editor.querySelector("[data-send-now]");if(sendNow)sendNow.hidden=!batchMode||!!reattachId;editor.classList.toggle("__gust_batch_editor",batchMode);const title=editor.querySelector("[data-editor-title]");if(title)title.textContent=reattachId?"Reattach comment":"Add a comment";const textarea=editor.querySelector("textarea");if(textarea)textarea.hidden=!!reattachId;const save=editor.querySelector("[data-save]");if(save){save.textContent=reattachId?"Save anchor":"Submit";save.hidden=batchMode&&!reattachId;const draftLabel=editor.querySelector("[data-as-draft-label]");if(draftLabel)draftLabel.hidden=batchMode||!!reattachId;}const hint=editor.querySelector("[data-editor-hint]");if(hint)hint.hidden=!!reattachId;editor.hidden=!editorOpen;editor.style.display=editorOpen?"block":"none";if(editorOpen){const target=editor.querySelector("[data-editor-target]");if(target){const selector=locatorFor(selectedElement,selectedPoint);const locator=JSON.parse(selector);renderCommentTarget(target,locator.selector);target.title=locator.selector||"(selector unavailable)";}updateEditorPosition();}}
  updateCommentsPanelPosition();
  scheduleRenderPath();
}
function closeCommentMode(){commentShortcutStartedAt=null;reattachId=null;oneShotComment=false;selecting=false;editorOpen=false;selectedElement=null;selectedPoint=null;gustSelection=false;editorAnchor=null;hoverPath=[];setHighlight(null);saveCommentMode();updateCommentUI();}
function beginCommentTool(oneShot){if(selecting||editorOpen){closeCommentMode();return;}reattachId=null;selecting=true;oneShotComment=!!oneShot;editorOpen=false;selectedElement=null;selectedPoint=null;gustSelection=false;editorAnchor=null;hoverPath=[];setHighlight(null);saveCommentMode();updateCommentUI();}
function startReattach(id){
  if(!commentState.some(function(c){return c.id===id&&c.state!=="done";}))return;
  closeCommentPopover();reattachId=id;oneShotComment=false;selecting=true;editorOpen=false;
  selectedElement=null;selectedPoint=null;hoverPath=[];setHighlight(null);saveCommentMode();updateCommentUI();
}
function resumeSelection(){selecting=true;editorOpen=false;selectedElement=null;selectedPoint=null;gustSelection=false;editorAnchor=null;hoverPath=[];setHighlight(null);updateCommentUI();}
/* Leaving the editor returns to persistent comment mode, except for the
   one-comment Ctrl+C shortcut, where it exits comment mode entirely. */
function finishCommentEdit(){if(oneShotComment&&!batchMode)closeCommentMode();else resumeSelection();}
/* Escape backs out of the current comment interaction. An open editor is
   cleared and left first. For the one-comment Ctrl+C shortcut an empty draft
   closes the dialog and exits comment mode, while a non-empty draft is kept
   open instead of being silently discarded. Permanent mode still clears the
   draft and returns to selection. */
function cancelCommentMode(){
  if(editorOpen){const editor=document.querySelector("[data-editor]"),box=editor&&editor.querySelector("textarea");const draft=box?String(box.value||""):"";if(editor&&(editor.dataset.pendingCreate==="1"||editor.dataset.sendPending==="1")){const result=editor.querySelector("[data-result]");if(result)result.textContent="Your draft is preserved. Retry Save or Send now before leaving this editor.";return true;}if(oneShotComment){if(draft.trim())return true;closeCommentMode();return true;}if(box)box.value="";if(reattachId)closeCommentMode();else resumeSelection();return true;}
  if(selecting){closeCommentMode();return true;}
  if(popoverCommentId){closeCommentPopover();return true;}
  return false;
}
function chooseSelection(e){if(!hoverPath.length)return;const editor=document.querySelector("[data-editor]");if(editor){editor.dataset.savedDraftId="";editor.dataset.savedDraftState="";editor.dataset.sendPending="";}const exclude=editor&&editor.querySelector("[data-exclude-label] input");if(exclude)exclude.checked=false;if(editor){const box=editor.querySelector("textarea");if(box){box.value="";box.readOnly=false;}}selectedIndex=Math.max(0,Math.min(selectedIndex,hoverPath.length-1));selectedElement=hoverPath[selectedIndex];
  gustSelection=!!e.ctrlKey&&isGustNodeOrPanel(selectedElement);
  const r=selectedElement.getBoundingClientRect();
  selectedPoint=r.width>0&&r.height>0?{x:Math.max(0,Math.min(1,(e.clientX-r.left)/r.width)),y:Math.max(0,Math.min(1,(e.clientY-r.top)/r.height))}:null;
  editorAnchor={x:e.clientX,y:e.clientY};
  selecting=false;editorOpen=true;hoverPath=[];setHighlight(null);updateCommentUI();const box=document.querySelector("[data-editor] textarea");if(box)box.focus();}
function cssEscape(v){ return window.CSS && CSS.escape ? CSS.escape(v) : String(v).replace(/[^a-zA-Z0-9_-]/g,"\\$&"); }
/* Attributes that name one node of Gust's own UI for as long as it lives: the
   thread id on a row and on its pin, and a log section's name. */
const gustIdentities = "[data-comment-id],[data-name]";
function gustIdentityOf(el){
  const anchor=el&&el.closest&&el.closest(gustIdentities);
  if(!anchor)return "";
  return anchor.getAttribute("data-comment-id")||anchor.getAttribute("data-name")||"";
}
/* Gust's own UI re-renders under a comment: the thread list is rebuilt on
   every poll and the log scrolls. A selector that counts positions therefore
   dies, so anchor it on the nearest stable id and give only the short path from
   that anchor down to the selected element. Empty when there is no anchor. */
function gustLocatorSelector(el){
  const anchor=el.closest(gustIdentities);
  if(!anchor)return "";
  const identity=gustIdentityOf(anchor);
  let scope="";for(let n=anchor.parentElement;n&&!scope;n=n.parentElement){ if(n.id)scope="#"+cssEscape(n.id); }
  const steps=[];
  for(let n=el;n&&n!==anchor;n=n.parentElement){
    const same=n.parentElement?Array.from(n.parentElement.children).filter(function(x){return x.tagName===n.tagName;}):[];
    steps.unshift(n.tagName.toLowerCase()+(same.length>1?":nth-of-type("+(same.indexOf(n)+1)+")":""));
    if(steps.length>4)return "";
  }
  const attr=anchor.hasAttribute("data-comment-id")?"data-comment-id":"data-name";
  const selector=scope+" "+anchor.tagName.toLowerCase()+"["+attr+"=\""+identity.replace(/\\/g,"\\\\").replace(/"/g,"\\\"")+"\"]"+steps.map(function(s){return " > "+s;}).join("");
  try{ return document.querySelectorAll(selector).length===1?selector:""; }catch(_){ return ""; }
}
/* True when the comment being saved is a Ctrl selection of Gust's own UI. A
   Ctrl+click on the host page captures exactly what a plain click captures. */
function isGustSelection(el){ return gustSelection && isGustNodeOrPanel(el); }
function locatorFor(el,point){
  const tag=el.tagName.toLowerCase();
  const gust=isGustSelection(el);
  let selector=gust?gustLocatorSelector(el):"";
  if(!selector&&(el===document.body||el===document.documentElement))selector=tag;
  if(!selector&&el.id){ const candidate="#"+cssEscape(el.id); if(document.querySelectorAll(candidate).length===1) selector=candidate; }
  if(!selector){
    const attrs=["data-testid","name","aria-label"];
    for(const a of attrs){ const v=el.getAttribute(a); if(v){ const candidate=tag+"["+a+"=\""+v.replace(/\\/g,"\\\\").replace(/"/g,"\\\"")+"\"]"; try{if(document.querySelectorAll(candidate).length===1){selector=candidate;break;}}catch(_){} } }
  }
  if(!selector){ let n=el, bits=[]; while(n&&n.nodeType===1&&n!==document.body&&bits.length<5){let bit=n.tagName.toLowerCase();if(n.parentElement){const same=Array.from(n.parentElement.children).filter(x=>x.tagName===n.tagName);if(same.length>1)bit+=":nth-of-type("+(same.indexOf(n)+1)+")";}bits.unshift(bit);const s=bits.join(" > ");try{if(document.querySelectorAll(s).length===1){selector=s;break;}}catch(_){} n=n.parentElement;} }
  const hasPrivateChildren=isSelfDevPanel(el)&&!!el.querySelector("details.__gust_log,#__gust_comments [data-comments]");
  const privateNode=!gust&&(isPrivatePanelNode(el)||hasPrivateChildren);
  const text=(el===document.body||el===document.documentElement||privateNode)?"":(commentAnchorV2?anchorText(el):legacyAnchorText(el)).slice(0,ANCHOR_TEXT_MAX);
  let count=0;try{count=selector?document.querySelectorAll(selector).length:0;}catch(_){}
  const r=el.getBoundingClientRect?el.getBoundingClientRect():null;
  const pagePoint=r?{x:r.left+r.width*(point?.x??1)+(typeof scrollX==="number"?scrollX:0),y:r.top+r.height*(point?.y??0)+(typeof scrollY==="number"?scrollY:0)}:null;
  const anchorId=commentAnchorV2?(el.id||""):"";
  const anchorDataId=commentAnchorV2&&el.getAttribute?(el.getAttribute("data-id")||""):"";
  const anchorAttr=commentAnchorV2?uniqueAttrHint(el):null;
  const anchorParent=commentAnchorV2&&el.parentElement?anchorUniqueSelector(el.parentElement):"";
  const scope=commentAnchorV2?similarScope(selector):"";
  return JSON.stringify({selector:selector,tag:tag,text:text,confidence:selector&&count===1?"high":"low",matches:count,point:point,pagePoint:pagePoint,gust:gust,identity:gust?gustIdentityOf(el):"",v2:commentAnchorV2,id:anchorId,dataId:anchorDataId,attr:anchorAttr,parent:anchorParent,scope:scope});
}
function safeOuterHTML(el){
  const gust=isGustSelection(el);
  if(el.matches("input[type=password],input[type=hidden]")||(!gust&&isPrivatePanelNode(el)))return "";
  const clone=el.cloneNode(true);
  if(clone.matches("textarea"))clone.textContent="";
  /* A Ctrl comment is about Gust's own UI, so it keeps the widget, the log and
     the comment list; every other comment stays free of injected chrome. */
  const strip="script,style,input[type=password],input[type=hidden]"+(gust?"":","+gustNodes+",details.__gust_log,#__gust_comments [data-comments]");
  clone.querySelectorAll(strip).forEach(n=>n.remove());
  clone.querySelectorAll("textarea").forEach(n=>{n.textContent="";});
  [clone].concat(Array.from(clone.querySelectorAll("*"))).forEach(function(n){
    if(n.matches&&n.matches("input[type=password],input[type=hidden]"))return;
    Array.from(n.attributes||[]).forEach(function(a){if(/^on/i.test(a.name)||/^(value|srcdoc)$/i.test(a.name)||/token|secret|password|auth|session|csrf/i.test(a.name)||/^data:image/i.test(a.value))n.removeAttribute(a.name);});
  });
  return clone.outerHTML.slice(0,12000);
}
// The thread list is independent of both selection mode and the status widget.
function toggleCommentsPanel(open){
  if(!commentUI)return;
  if(open===undefined)open=commentUI.hidden;
  commentUI.hidden=!open;
  updateCommentsPanelPosition();
  if(commentPageCount)commentPageCount.setAttribute("aria-expanded",String(open));
  if(open){const close=commentUI.querySelector("[data-close-comments]");if(close)close.focus();}
  else if(commentPageCount&&!commentPageCount.hidden)commentPageCount.focus();
}
function handleCommentEscape(){
  if(commentUI&&!commentUI.hidden&&!editorOpen&&!popoverCommentId){toggleCommentsPanel(false);return true;}
  return cancelCommentMode();
}
function mountCommentBubble(){
  if(commentBubble)return;
  commentBubble=document.createElement("button");commentBubble.id="__gust_comment_bubble";commentBubble.type="button";commentBubble.title="Add comment";commentBubble.setAttribute("aria-label","Add comment");commentBubble.setAttribute("aria-pressed","false");commentBubble.innerHTML=commentAddIconSvg;commentBubble.addEventListener("click",function(e){e.stopPropagation();beginCommentTool();});
  commentUnreadBadge=document.createElement("button");commentUnreadBadge.id="__gust_comment_unread_badge";commentUnreadBadge.type="button";commentUnreadBadge.hidden=true;commentUnreadBadge.title="No new comment threads";commentUnreadBadge.setAttribute("aria-label","No new comment threads");commentUnreadBadge.setAttribute("aria-live","polite");commentUnreadBadge.addEventListener("click",function(e){e.preventDefault();e.stopPropagation();openFirstUnreadComment();});
  document.body.appendChild(commentBubble);document.body.appendChild(commentUnreadBadge);
  commentPageCount=document.createElement("button");commentPageCount.type="button";commentPageCount.id="__gust_comment_page_count";commentPageCount.dataset.gustOverlay="";commentPageCount.hidden=true;commentPageCount.setAttribute("aria-live","polite");commentPageCount.setAttribute("aria-expanded","false");commentPageCount.setAttribute("aria-controls","__gust_comments");commentPageCount.addEventListener("click",function(e){e.preventDefault();e.stopPropagation();toggleCommentsPanel();});document.body.appendChild(commentPageCount);
  batchSendButton=document.createElement("button");batchSendButton.type="button";batchSendButton.id="__gust_batch_send";batchSendButton.dataset.gustOverlay="";batchSendButton.textContent="0 comments in draft · Send";batchSendButton.hidden=true;batchSendButton.addEventListener("click",sendCommentBatch);document.body.appendChild(batchSendButton);
}
function createCommentUI(){
  if(commentUI)return;
  commentUI=document.createElement("div"); commentUI.id="__gust_comments";commentUI.dataset.gustOverlay="";commentUI.hidden=true;commentUI.setAttribute("role","region");commentUI.setAttribute("aria-label","Comments");
  const modeTitle=document.createElement("span");modeTitle.dataset.modeTitle="";modeTitle.textContent="Comment Mode";modeTitle.hidden=true;commentToolbar.insertBefore(modeTitle,windButton);
  const autoLabel=document.createElement("label");autoLabel.dataset.autosubmitLabel="";autoLabel.className="__gust_autosubmit";autoLabel.hidden=true;
  const auto=document.createElement("input");auto.type="checkbox";auto.checked=true;auto.dataset.autosubmit="";autoLabel.append(auto,document.createTextNode("Autosubmit"));
  const status=document.createElement("div");status.dataset.status="";
  const crumbs=document.createElement("div");crumbs.id="__gust_selected_path";crumbs.dataset.crumbs="";crumbs.dataset.gustOverlay="";crumbs.hidden=true;
  document.documentElement.appendChild(crumbs);

  const listHeader=document.createElement("div");listHeader.className="__gust_comments_header";
  const listTitle=document.createElement("span");listTitle.textContent="Comments";
  const count=document.createElement("span");count.dataset.commentCount="";count.className="__gust_comments_count";
  const closePanel=document.createElement("button");closePanel.type="button";closePanel.dataset.closeComments="";closePanel.textContent="×";closePanel.setAttribute("aria-label","Close comments panel");closePanel.addEventListener("click",function(){toggleCommentsPanel(false);});
  listHeader.append(listTitle,count,closePanel);
  const submitResult=document.createElement("span");submitResult.dataset.submitResult="";
  const pollError=document.createElement("div");pollError.dataset.pollError="";
  const list=document.createElement("div");list.dataset.comments="";
  const editor=document.createElement("div");editor.id="__gust_comment_editor";editor.dataset.editor="";editor.dataset.gustOverlay="";editor.hidden=true;
  const target=document.createElement("div");target.className="__gust_popover_path __gust_editor_target";target.dataset.editorTarget="";
  const textarea=document.createElement("textarea");textarea.placeholder="Describe this element";textarea.maxLength=8192;textarea.setAttribute("aria-label","Comment feedback");
  editor.setAttribute("role","dialog");editor.setAttribute("aria-label","Add a comment");
  const close=document.createElement("button");close.type="button";close.textContent="×";close.setAttribute("aria-label","Close comment editor");close.addEventListener("click",function(){if(pendingCreate||editor.dataset.sendPending==="1"){result.textContent="Save or Send now must finish before closing; your draft is preserved.";return;}textarea.value="";result.textContent="";if(reattachId)closeCommentMode();else finishCommentEdit();});
  const excludeBatchLabel=document.createElement("label");excludeBatchLabel.dataset.excludeLabel="";excludeBatchLabel.hidden=true;const excludeBatch=document.createElement("input");excludeBatch.type="checkbox";excludeBatch.checked=false;excludeBatchLabel.append(excludeBatch,document.createTextNode("Exclude from batch"));
  let sendNowRequested=false;
  let pendingCreate=null;
  const draftLabel=document.createElement("label");draftLabel.dataset.asDraftLabel="";
  const asDraft=document.createElement("input");asDraft.type="checkbox";asDraft.dataset.asDraft="";
  try{asDraft.checked=localStorage.getItem("__gust_comment_as_draft")==="true";}catch(_){}
  asDraft.addEventListener("change",function(){try{localStorage.setItem("__gust_comment_as_draft",String(asDraft.checked));}catch(_){}});
  draftLabel.append(asDraft,document.createTextNode("as draft"));
  const save=document.createElement("button");save.type="button";save.dataset.save="";save.textContent="Submit";
  const saveDraft=document.createElement("button");saveDraft.type="button";saveDraft.dataset.saveDraft="";saveDraft.textContent="Save draft";saveDraft.hidden=true;saveDraft.addEventListener("click",function(){if(save.disabled)return;sendNowRequested=false;save.click();});
  const sendNow=document.createElement("button");sendNow.type="button";sendNow.dataset.sendNow="";sendNow.textContent="Send now";sendNow.hidden=true;sendNow.addEventListener("click",function(){if(save.disabled)return;sendNowRequested=true;save.click();});
  const result=document.createElement("span");result.dataset.result="";
  textarea.addEventListener("keydown",function(e){if(e.key==="Enter"&&e.ctrlKey&&!e.isComposing){e.preventDefault();sendNowRequested=false;save.click();}});
  save.addEventListener("click",function(){
    if(save.disabled)return;
    const wantsSendNow=sendNowRequested;sendNowRequested=false;
    const shouldAutoSubmit=!batchMode&&auto.checked&&!asDraft.checked&&!wantsSendNow;
    const el=selectedElement; const text=textarea.value.trim();
    if(reattachId){
      if(!el){result.textContent="Choose an element.";return;}
      const id=reattachId;save.disabled=true;result.textContent="Saving anchor…";
      fetch("/__gust/comments/"+encodeURIComponent(id)+"/reattach",{method:"POST",headers:{"Content-Type":"application/json"},body:JSON.stringify({path:location.pathname,locator:locatorFor(el,selectedPoint),html:safeOuterHTML(el)})})
        .then(function(r){return r.json().catch(function(){return {};}).then(function(data){if(!r.ok)throw new Error(data.error&&data.error.message||("Request failed ("+r.status+")"));return data;});})
        .then(function(){result.textContent="";closeCommentMode();refreshComments();})
        .catch(function(e){result.textContent="Could not reattach: "+e.message;})
        .finally(function(){save.disabled=false;});
      return;
    }
    if(editor.dataset.savedDraftId){
      if(!wantsSendNow){editor.dataset.sendPending="";textarea.value="";result.textContent="Draft saved.";finishCommentEdit();return;}
      save.disabled=true;editor.dataset.sendPending="1";result.textContent="Sending draft…";
      submitCreatedComment(editor.dataset.savedDraftId,result,editor.dataset.savedDraftState).then(function(){textarea.value="";editor.dataset.savedDraftId="";editor.dataset.sendPending="";result.textContent="Comment submitted.";finishCommentEdit();}).catch(function(e){result.textContent="Send failed: "+e.message+" — retry Send now or save the draft.";}).finally(function(){save.disabled=false;});
      return;
    }
    if(!pendingCreate){
      if(!el||!text){result.textContent="Choose an element and enter a comment.";return;}
      try { pendingCreate={id:newCommentRequestID(),body:{id:"",path:location.pathname,text:text,locator:locatorFor(el,selectedPoint),html:safeOuterHTML(el),inBatch:batchMode&&!excludeBatch.checked&&!wantsSendNow}};pendingCreate.body.id=pendingCreate.id;editor.dataset.pendingCreate="1"; }
      catch(e){result.textContent=e.message;return;}
    }
    const create=pendingCreate,sendAfterCreate=wantsSendNow;
    save.disabled=true;textarea.readOnly=true;result.textContent=create.id?"Saving draft safely…":"Saving…";
    fetch("/__gust/comments",{method:"POST",headers:{"Content-Type":"application/json"},body:JSON.stringify(create.body)})
      .then(function(r){return r.json().catch(function(){return {};}).then(function(data){if(!r.ok){const failure=new Error(data.error&&data.error.message||("Request failed ("+r.status+")"));failure.definitive=r.status>=400&&r.status<500;throw failure;}return data;});})
      .then(function(comment){if(!comment||comment.id!==create.id||!["created","submitted","seen","review","done"].includes(comment.state))throw new Error("Invalid save response.");pendingCreate=null;editor.dataset.pendingCreate="";textarea.readOnly=sendAfterCreate;editor.dataset.savedDraftId=comment.id;editor.dataset.savedDraftState=comment.state||"created";editor.dataset.sendPending="";refreshComments();
        if(sendAfterCreate){editor.dataset.sendPending="1";result.textContent="Sending draft…";return submitCreatedComment(comment.id,result,comment.state).then(function(){textarea.value="";editor.dataset.savedDraftId="";editor.dataset.sendPending="";result.textContent="Comment submitted.";finishCommentEdit();}).catch(function(e){editor.dataset.sendPending="1";result.textContent="Send failed: "+e.message+" — retry Send now or save the draft.";});}
        textarea.value="";result.textContent="Draft saved.";finishCommentEdit();
        if(!shouldAutoSubmit)return;
        submitResult.textContent="Submitting…";
        return submitCreatedComment(comment.id,submitResult,comment.state).catch(function(e){submitResult.textContent="Autosubmit failed: "+e.message+" — use this draft's Send now action to retry.";refreshComments();});
      })
      .catch(function(e){if(e.definitive){pendingCreate=null;editor.dataset.pendingCreate="";textarea.readOnly=false;result.textContent="Could not save: "+e.message;}else {result.textContent="Save outcome unclear: "+e.message+" — retry this save safely before editing or closing.";}}).finally(function(){save.disabled=false;});
  });
  const title=document.createElement("strong");title.textContent="Add a comment";title.dataset.editorTitle="";
  const hint=document.createElement("small");hint.textContent="Ctrl+Enter to submit";hint.dataset.editorHint="";
  editor.append(close,title,target,textarea,excludeBatchLabel,draftLabel,save,saveDraft,sendNow,hint,result);
  const editorStyle=document.createElement("style");editorStyle.textContent=
    '#__gust_comment_editor{position:fixed;display:none;z-index:2147483647;width:min(320px,calc(100vw - 24px));max-height:calc(100vh - 24px);overflow:auto;box-sizing:border-box;padding:0 12px 10px;color-scheme:dark;background:#222427;color:#e8eaed;border:1px solid #484c52;border-radius:2px;box-shadow:0 6px 18px #0006;font:13px/1.45 system-ui,sans-serif}'+
    '#__gust_comment_editor strong{display:block;margin:0 -12px;padding:10px 40px 10px 12px;border-bottom:1px solid #484c52;font-size:13px;font-weight:650}'+
    '#__gust_comment_editor .__gust_editor_target{display:flex;align-items:center;flex-wrap:wrap;gap:5px;min-width:0;margin:0 -12px 12px;padding:9px 12px;background:#292c30;border-bottom:1px solid #484c52;color:#b9bec6;font:11px ui-monospace,SFMono-Regular,Menlo,monospace;direction:ltr;text-align:left}'+
    '#__gust_comment_editor .__gust_editor_target:before{content:"Selected element";flex-basis:100%%;color:#b9bec6;font:600 10px/1.4 system-ui,sans-serif;letter-spacing:.04em;text-transform:uppercase}'+
    '#__gust_comment_editor .__gust_popover_path_icon{display:inline-flex;flex:none;width:14px;height:14px}'+
    '#__gust_comment_editor .__gust_popover_path_icon svg{display:block;width:100%%;height:100%%}'+
    '#__gust_comment_editor .__gust_popover_path_text{display:block;flex:1;min-width:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;direction:rtl;text-align:left}'+
    '#__gust_comment_editor textarea[hidden]{display:none}'+
    '#__gust_comment_editor textarea{display:block;box-sizing:border-box;width:100%%;min-height:100px;resize:vertical;margin:0 0 12px;padding:9px;background:#292c30;color:#e8eaed;border:1px solid #626870;border-radius:1px;outline:none;font:12px/1.6 ui-monospace,SFMono-Regular,Menlo,Monaco,Consolas,monospace}'+
    '#__gust_comment_editor textarea:focus{outline:2px solid #aeb5bf;outline-offset:1px}'+
    '#__gust_comment_editor button{cursor:pointer;font:inherit}'+
    '#__gust_comment_editor button[aria-label="Close comment editor"]{position:absolute;right:8px;top:6px;padding:2px 8px;border:0;border-radius:1px;background:transparent;color:#b9bec6;font-size:20px}'+
    '#__gust_comment_editor button[aria-label="Close comment editor"]:hover{color:#e8eaed;background:#34383e}'+
    '#__gust_comment_editor button:not([aria-label]){padding:6px 10px;border:1px solid #626870;border-radius:1px;background:#e8eaed;color:#222427;font-size:12px;font-weight:600}'+
    '#__gust_comment_editor button:not([aria-label]):hover{background:#fff}'+
    '#__gust_comment_editor button:focus-visible{outline:2px solid #aeb5bf;outline-offset:2px}'+
    '#__gust_comment_editor small{display:block;margin:10px 0 0;padding-top:8px;border-top:1px solid #484c52;color:#b9bec6;font:11px ui-monospace,SFMono-Regular,Menlo,monospace}'+
    '#__gust_comment_editor [data-result]{display:block;margin-top:6px;color:#cdd1d7;font-size:12px}'+
    '#__gust_comment_editor [data-exclude-label]{display:block;margin:0 -12px 10px;padding:7px 12px;border-top:1px solid #484c52;border-bottom:1px solid #484c52;background:#292c30;color:#b9bec6;font-size:11px}'+
    '#__gust_comment_editor [data-as-draft-label]{display:flex;align-items:center;gap:6px;margin:0 0 10px;color:#b9bec6;cursor:pointer}'+
    '#__gust_comment_editor button[data-save-draft]{margin-right:6px;background:#292c30;color:#e8eaed}'+
    '#__gust_comment_editor button[data-save-draft]:hover{background:#34383e}';
  const batchStyle=document.createElement("style");batchStyle.textContent='#__gust_batch_send[hidden],#__gust_comment_editor [hidden]{display:none!important}html.__gust_batch_mode .__gust_highlight{outline-color:#3b82f6!important}html.__gust_selecting.__gust_batch_mode,html.__gust_selecting.__gust_batch_mode *{cursor:'+batchCursor+'!important}html.__gust_selecting.__gust_ctrl.__gust_batch_mode #__gust_comment_bubble,html.__gust_selecting.__gust_ctrl.__gust_batch_mode #__gust_comment_bubble *{cursor:'+batchCursor+'!important}html.__gust_selecting.__gust_batch_mode #__gust_widget,html.__gust_selecting.__gust_batch_mode #__gust_widget *,html.__gust_selecting.__gust_batch_mode [data-gust-overlay],html.__gust_selecting.__gust_batch_mode [data-gust-overlay] *{cursor:auto!important}html.__gust_selecting #__gust_batch_send,html.__gust_selecting.__gust_batch_mode #__gust_batch_send{cursor:pointer!important}html.__gust_batch_mode #__gust_comment_bubble{color:#60a5fa;border-color:#3b82f6;background:#172554}#__gust_batch_send{position:fixed;right:62px;bottom:18px;z-index:2147483646;padding:7px 11px;border:1px solid #484c52;border-radius:2px;background:#222427;color:#e8eaed;box-shadow:0 6px 18px #0006;font:12px/1.2 system-ui,sans-serif;cursor:pointer}#__gust_batch_send:hover{background:#292c30}#__gust_batch_send:focus-visible{outline:2px solid #3b82f6;outline-offset:2px}html.__gust_batch_mode #__gust_batch_send{color:#bfdbfe;border-color:#3b82f6;background:#1e3a8a}html.__gust_batch_mode #__gust_comment_toolbar button[aria-pressed=true]{color:#bfdbfe;border-color:#3b82f6;background:#1e3a8a}#__gust_comment_editor.__gust_batch_editor{border-color:#6088b3}#__gust_comment_editor.__gust_batch_editor [data-exclude-label]{border-left:2px solid #6088b3}#__gust_comment_editor.__gust_batch_editor input{accent-color:#3b82f6}';
  document.documentElement.append(editorStyle,batchStyle,editor);
  commentUI.append(status,listHeader,submitResult,pollError,list,autoLabel);
  document.body.appendChild(commentUI);
  mountCommentBubble();
  updateCommentUI();
}
function updateHoverPath(target, ctrlKey){
  const result=meaningfulPath(target,ctrlKey),path=result.path;
  if(!path.length){hoverPath=[];setHighlight(null);updateCommentUI();return false;}
  hoverPath=path;selectedIndex=result.guessedIndex;setHighlight(hoverPath[selectedIndex]);updateCommentUI();return true;
}
function syncCommentModifier(e){document.documentElement.classList.toggle("__gust_ctrl",selecting&&e.ctrlKey);}
document.addEventListener("keydown",syncCommentModifier,true);
document.addEventListener("keyup",syncCommentModifier,true);
window.addEventListener("blur",function(){document.documentElement.classList.remove("__gust_ctrl");});
document.addEventListener("mousemove",function(e){
  syncCommentModifier(e);
  if(!selecting)return;
  if(blockedCommentTarget(e.target,e.ctrlKey)){hoverPath=[];setHighlight(null);updateCommentUI();return;}
  updateHoverPath(e.target,e.ctrlKey);
},true);
document.addEventListener("mouseout",function(e){if(selecting&&!e.relatedTarget){hoverPath=[];setHighlight(null);updateCommentUI();}},true);
window.addEventListener("scroll",function(){if(editorOpen)updateEditorPosition();},true);
window.addEventListener("resize",function(){if(editorOpen)updateEditorPosition();scheduleRenderPath();});
/* Ctrl+C enters single-shot selection; a second press within 350ms upgrades
   it to batch. A later press exits either mode. Native copy stays untouched. */
function isCopyableEditable(el){
  if(!el||el.nodeType!==1)return false;
  if(el.isContentEditable)return true;
  return !!(el.closest&&el.closest("input,textarea,select"));
}
function hasTextSelection(){
  const sel=window.getSelection&&window.getSelection();
  return !!(sel&&!sel.isCollapsed&&String(sel).length>0);
}
function copyShortcut(e){
  return !!e&&(e.ctrlKey||e.metaKey)&&!e.altKey&&!e.shiftKey&&String(e.key).toLowerCase()==="c";
}
function beginOneCommentMode(e){
  if(!copyShortcut(e)||isCopyableEditable(e.target))return false;
  if(editorOpen||popoverCommentId||hasTextSelection())return false;
  if(e.preventDefault)e.preventDefault();
  if(e.repeat)return true;
  const now=Date.now();
  if(selecting){
    if(oneShotComment&&!batchMode&&commentShortcutStartedAt!==null&&now-commentShortcutStartedAt>=0&&now-commentShortcutStartedAt<=350){
      batchMode=true;oneShotComment=false;commentShortcutStartedAt=null;saveBatchMode();saveCommentMode();updateCommentUI();
    }else{batchMode=false;saveBatchMode();closeCommentMode();}
    return true;
  }
  batchMode=false;saveBatchMode();beginCommentTool(true);commentShortcutStartedAt=now;
  return true;
}
document.addEventListener("keydown",function(e){
  if(beginOneCommentMode(e))return;if(e.key==="Escape"&&handleCommentEscape()){e.preventDefault();e.stopPropagation();}
},true);
/* A native disabled control never fires the click that would anchor a comment:
   the browser suppresses it, and disabled:pointer-events-none styles keep the
   hit test on an ancestor. Selection mode restores pointer events on disabled
   controls (see the stylesheet) and picks them from pointerdown instead of
   click. The one click that follows the gesture is swallowed so the pick can
   never fall through and activate a host control; the next pointerdown clears
   the flag, keeping later editor clicks untouched. */
let suppressSelectionClick = false;
function disabledCommentTarget(el){ return !!(el && el.closest && el.closest(":disabled,[aria-disabled=true]")); }
document.addEventListener("pointerdown",function(e){
  suppressSelectionClick=false;
  if(!selecting||e.button!==0)return;
  if(!disabledCommentTarget(e.target))return;
  if(blockedCommentTarget(e.target,e.ctrlKey))return;
  if(!updateHoverPath(e.target,e.ctrlKey))return;
  e.preventDefault();e.stopPropagation();e.stopImmediatePropagation();
  suppressSelectionClick=true;
  chooseSelection(e);
},true);
document.addEventListener("click",function(e){
  if(!suppressSelectionClick)return;
  suppressSelectionClick=false;
  // Keyboard and programmatic clicks are not part of the pointer gesture.
  if(e.detail===0)return;
  e.preventDefault();e.stopPropagation();e.stopImmediatePropagation();
},true);
document.addEventListener("click",function(e){
  syncCommentModifier(e);
  if(!selecting||blockedCommentTarget(e.target,e.ctrlKey))return;
  if(!updateHoverPath(e.target,e.ctrlKey))return;
  e.preventDefault();e.stopPropagation();e.stopImmediatePropagation();
  chooseSelection(e);
},true);
document.addEventListener("click",function(e){
  if(!popoverCommentId||!commentPopover||commentPopover.hidden)return;
  if(commentPopover.contains(e.target))return;
  if(e.target&&e.target.closest&&e.target.closest(".__gust_pin"))return;
  closeCommentPopover();
});
function loadCommentMode(){
  try { return sessionStorage.getItem("__gust_comment_mode") === "1"; } catch (_) { return false; }
}
function saveCommentMode(){
  try { sessionStorage.setItem("__gust_comment_mode", (selecting||editorOpen) ? "1" : "0"); } catch (_) {}
}
function loadBatchMode(){try{return sessionStorage.getItem("__gust_batch_mode")==="1";}catch(_){return false;}}
function saveBatchMode(){try{sessionStorage.setItem("__gust_batch_mode",batchMode?"1":"0");}catch(_){}}
function loadWind(){
  try { return localStorage.getItem("__gust_wind") === "1"; } catch (_) { return false; }
}
function clearWind(){
  clearTimeout(windTimer);windTimer=null;
  if(windFrame!==null){cancelAnimationFrame(windFrame);windFrame=null;}
  if(windOverlay){windOverlay.remove();windOverlay=null;}
}
function windTraceCount(){
  const roll=Math.random();
  // Usually one trace; four or five are occasional accents.
  return roll<.70?1:roll<.85?2:roll<.94?3:roll<.98?4:5;
}
function scheduleWind(immediate){
  if(!windEnabled||windMotion.matches||document.hidden)return;
  // Start on activation, then leave a three-to-seven-second gap after each gust.
  windTimer=setTimeout(function(){
    windTimer=null;
    if(!windEnabled||windMotion.matches||document.hidden)return;
    windOverlay=document.createElement("div");windOverlay.id="__gust_wind";
    windOverlay.setAttribute("aria-hidden","true");windOverlay.dataset.gustOverlay="";
    windOverlay.innerHTML='<svg viewBox="0 0 1200 800" preserveAspectRatio="none" aria-hidden="true"></svg>';
    document.documentElement.appendChild(windOverlay);
    const svg=windOverlay.querySelector("svg"), traces=[];
    for(let n=0;n<windTraceCount();n++){
      const y=130+Math.random()*540, rise=80+Math.random()*100, dip=50+Math.random()*110;
      const path=document.createElementNS("http://www.w3.org/2000/svg","path");
      path.setAttribute("d","M-100 "+y+" C180 "+(y-rise)+" 340 "+(y+dip)+" 620 "+(y-50)+" S960 "+(y-rise)+" 1300 "+(y-20));
      svg.appendChild(path);
      const length=path.getTotalLength(), delay=Math.random()*1500;
      path.style.strokeDasharray="180 "+(length+180);
      path.style.strokeDashoffset="180";
      path.style.setProperty("--gust-wind-end",-(length+180));
      path.style.animationDelay=delay+"ms";
      const trace={path:path,length:length,delay:delay,sparks:[]};
      for(let i=0;i<2+Math.floor(Math.random()*2);i++){
        const spark=document.createElementNS("http://www.w3.org/2000/svg","circle");
        spark.setAttribute("r",2+Math.random()*2);spark.setAttribute("class","__gust_wind_follow");
        svg.appendChild(spark);
        trace.sparks.push({offset:8+Math.random()*140,jitter:(Math.random()-.5)*24,el:spark});
      }
      traces.push(trace);
    }
    // Nearby sparks track their own trace's dash; separate wanderers live 3–10 seconds.
    const started=performance.now(), period=9000;
    function moveFollowers(now){
      let running=false;
      traces.forEach(function(tr){
        const elapsed=(now-started-tr.delay)/period;
        if(elapsed<0||elapsed>1)return;
        running=running||elapsed<1;
        const at=(tr.length+360)*elapsed;
        tr.sparks.forEach(function(f){
          const s=at-f.offset;
          if(s<0||s>tr.length){f.el.style.opacity="0";return;}
          const p=tr.path.getPointAtLength(s),next=tr.path.getPointAtLength(Math.min(s+2,tr.length));
          const angle=Math.atan2(next.y-p.y,next.x-p.x);
          f.el.setAttribute("cx",p.x-Math.sin(angle)*f.jitter);
          f.el.setAttribute("cy",p.y+Math.cos(angle)*f.jitter);
          f.el.style.opacity="1";
        });
      });
      windFrame=running?requestAnimationFrame(moveFollowers):null;
    }
    windFrame=requestAnimationFrame(moveFollowers);
    for(let i=0;i<3+Math.floor(Math.random()*4);i++){
      const spark=document.createElement("i");spark.className="__gust_wind_wander";
      spark.style.top=(10+Math.random()*80)+"%%";
      spark.style.left=(5+Math.random()*85)+"%%";
      spark.style.animationDuration=(3+Math.random()*7)+"s";
      windOverlay.appendChild(spark);
    }
    // A trace needs up to 10.5s to clear the viewport; wait for wanderers too.
    windTimer=setTimeout(function(){clearWind();scheduleWind();},11000);
  },immediate?0:3000+Math.random()*4000);
}
function setWind(enabled){
  windEnabled=enabled;
  if(windButton)windButton.setAttribute("aria-pressed",String(enabled));
  try { localStorage.setItem("__gust_wind",enabled?"1":"0"); } catch (_) {}
  clearWind();scheduleWind(enabled);
}
windMotion.addEventListener("change",function(){clearWind();scheduleWind();});
document.addEventListener("visibilitychange",function(){clearWind();scheduleWind();});
function loadSound(){
  try { return localStorage.getItem("__gust_sound") === "1"; } catch (_) { return false; }
}
function loadSoundRevealed(){
  try { return sessionStorage.getItem("__gust_sound_revealed") === "1"; } catch (_) { return false; }
}
// revealSound keeps the second icon visible until a hard restart (new tab).
function revealSound(){
  soundRevealed=true;
  try { sessionStorage.setItem("__gust_sound_revealed","1"); } catch (_) {}
}
function applySoundIcon(){
  if(soundIcon){
    soundIcon.hidden=!(soundEnabled||soundRevealed);
    soundIcon.setAttribute("aria-pressed",String(soundEnabled));
    soundIcon.innerHTML=soundEnabled?soundOnSvg:soundOffSvg;
    soundIcon.title=soundEnabled?"Sound on":"Sound paused";
    soundIcon.setAttribute("aria-label",soundEnabled?"Pause sound":"Play sound");
  }
  if(soundButton){
    soundButton.setAttribute("aria-pressed",String(soundEnabled));
    soundButton.innerHTML=soundEnabled?soundOnSvg:soundOffSvg;
    soundButton.title=soundEnabled?"Sound on":"Sound off";
    soundButton.setAttribute("aria-label",soundEnabled?"Turn sound off":"Turn sound on");
  }
}
const soundVolume=0.8;
function ensureRain(){
  if(rainAudio)return rainAudio;
  const url=soundAssets["rain-light-loop"];
  if(!url)return null;
  rainAudio=new Audio(url);
  rainAudio.loop=true;
  rainAudio.volume=soundVolume;
  rainAudio.preload="auto";
  return rainAudio;
}
function ensureThunder(){
  if(thunderAudio)return thunderAudio;
  const url=soundAssets["thunder-deep-rumble"];
  if(!url)return null;
  thunderAudio=new Audio(url);
  thunderAudio.volume=soundVolume;
  thunderAudio.preload="auto";
  return thunderAudio;
}
function playThunder(){
  const track=ensureThunder();
  if(!track){scheduleThunder();return;}
  try { track.currentTime=0; } catch (_) {}
  // Space gusts 3-5 minutes after the previous clip actually finishes.
  track.onended=function(){
    track.onended=null;
    if(soundEnabled)scheduleThunder();
  };
  const played=track.play();
  if(played&&played.catch)played.catch(function(){ if(track.onended)track.onended(); });
}
function scheduleThunder(){
  if(thunderTimer)return;
  const gap=180000+Math.random()*120000;
  thunderTimer=setTimeout(function(){
    thunderTimer=null;
    if(!soundEnabled)return;
    playThunder();
  },gap);
}
function armSoundUnlock(){
  if(soundUnlockArmed)return;
  soundUnlockArmed=true;
  const unlock=function(){
    document.removeEventListener("pointerdown",unlock,true);
    document.removeEventListener("keydown",unlock,true);
    soundUnlockArmed=false;
    if(soundEnabled)playSound();
  };
  document.addEventListener("pointerdown",unlock,true);
  document.addEventListener("keydown",unlock,true);
}
function playSound(){
  const rain=ensureRain();
  if(rain){
    const played=rain.play();
    if(played&&played.catch)played.catch(function(){armSoundUnlock();});
  }
  scheduleThunder();
}
// Pause instead of muting so no sound plays while the icon shows sound-off.
function pauseSound(){
  if(rainAudio)rainAudio.pause();
  if(thunderAudio)thunderAudio.pause();
  if(thunderTimer){clearTimeout(thunderTimer);thunderTimer=null;}
}
function setSound(enabled){
  soundEnabled=enabled;
  if(enabled)revealSound();
  try { localStorage.setItem("__gust_sound",enabled?"1":"0"); } catch (_) {}
  applySoundIcon();
  if(enabled)playSound();else pauseSound();
}
function createToolbar(){
  commentToolbar=document.createElement("div");commentToolbar.id="__gust_comment_toolbar";
  windButton=document.createElement("button");windButton.type="button";
  windButton.title="Wind effect";windButton.setAttribute("aria-label","Wind effect");
  windButton.setAttribute("aria-pressed","false");windButton.id="__gust_wind_button";
  windButton.innerHTML='<svg viewBox="0 0 256 256" fill="none" aria-hidden="true"><path d="M128 192c3 9 14 16 24 16a24 24 0 0 0 0-48H40M96 64c3-9 14-16 24-16a24 24 0 0 1 0 48H24M184 96c3-9 14-16 24-16a24 24 0 0 1 0 48H32" stroke="currentColor" stroke-width="16" stroke-linecap="round" stroke-linejoin="round"/></svg>';
  windButton.addEventListener("click",function(){setWind(!windEnabled);});
  commentToolbar.appendChild(windButton);
  if(soundsOn){
    soundButton=document.createElement("button");soundButton.type="button";
    soundButton.setAttribute("aria-pressed","false");soundButton.id="__gust_sound_button";
    soundButton.addEventListener("click",function(){setSound(!soundEnabled);});
    commentToolbar.appendChild(soundButton);
  }
  windEnabled=loadWind();windButton.setAttribute("aria-pressed",String(windEnabled));scheduleWind(true);
  if(soundsOn){
    soundEnabled=loadSound();soundRevealed=loadSoundRevealed();applySoundIcon();
    if(soundEnabled){armSoundUnlock();playSound();}
  }
}
function loadPinned(){
  try { return localStorage.getItem("__gust_pinned") === "1"; } catch (_) { return false; }
}
function savePinned(){
  try { localStorage.setItem("__gust_pinned", pinned ? "1" : "0"); } catch (_) {}
}
function mountIcon(){
  if (document.getElementById("__gust_icon")) { gustIcon = document.getElementById("__gust_icon"); applyIconState(); return; }
  let style = document.getElementById("__gust_icon_style");
  if (!style) {
    style = document.createElement("style");
    style.id = "__gust_icon_style";
    style.textContent = "#__gust_widget{position:fixed;right:16px;top:16px;z-index:2147483647;display:flex;flex-direction:column;align-items:flex-end;gap:8px;max-height:calc(100vh - 16px)}#__gust_panel{display:none;box-sizing:border-box;color-scheme:dark;background:#222427;color:#e8eaed;font:12px/1.5 system-ui,sans-serif;padding:10px 12px;border-radius:2px;border:1px solid #484c52;box-shadow:0 6px 18px #0006;white-space:normal;width:min(420px,calc(100vw - 32px));max-height:calc(100vh - 52px);min-height:0;overflow:auto;overflow-wrap:anywhere}#__gust_widget.__gust_open #__gust_panel{display:block}#__gust_widget.__gust_wide #__gust_panel{width:min(520px,calc(100vw - 32px));white-space:normal}#__gust_panel .__gust_panel_header{display:flex;align-items:baseline;gap:8px;padding:0 0 8px;margin-bottom:3px;border-bottom:1px solid #484c52}#__gust_panel .__gust_panel_header strong{font-size:14px;font-weight:650}#__gust_panel .__gust_panel_header span{color:#b9bec6;font-size:11px}#__gust_panel .__gust_row{display:flex;justify-content:space-between;gap:16px;padding:4px 0;border-bottom:1px solid #484c5255}#__gust_panel .__gust_label{color:#b9bec6}#__gust_panel .__gust_group{margin-top:8px;padding:8px;border:1px solid #484c52;border-radius:2px;background:#292c30;white-space:normal}#__gust_panel .__gust_group_title{color:#e8eaed;font-weight:600;margin-bottom:2px}#__gust_panel .__gust_notice{display:block;color:#b9bec6;margin-top:2px;white-space:normal;max-width:100%%}#__gust_panel .__gust_log{margin-top:4px;white-space:normal}#__gust_panel .__gust_log summary{cursor:pointer;color:#b9bec6}#__gust_panel .__gust_log summary:focus-visible{outline:2px solid #aeb5bf;outline-offset:2px}#__gust_panel .__gust_log pre{max-height:200px;max-width:100%%;overflow:auto;margin:4px 0 0;padding:6px 8px;background:#222427;border:1px solid #484c52;border-radius:2px;white-space:pre-wrap;word-break:break-word;font:11px/1.5 ui-monospace,SFMono-Regular,Menlo,monospace}#__gust_panel .__gust_log code{font:inherit;background:transparent;padding:0;border:0;color:inherit}#__gust_panel .__gust_dot{display:inline-block;width:8px;height:8px;border-radius:50%%;margin-right:6px;vertical-align:middle}#__gust_comment_toolbar{display:flex;align-items:center;gap:0;border-top:1px solid #484c52;padding-top:8px;margin-top:8px}#__gust_comment_toolbar button{display:grid;place-items:center;box-sizing:border-box;width:32px;height:30px;padding:4px;border:1px solid #484c52;border-right-width:0;border-radius:0;background:#292c30;color:#b9bec6;cursor:pointer}#__gust_comment_toolbar button:last-child{border-right-width:1px}#__gust_comment_toolbar button:hover,#__gust_comment_toolbar button[aria-pressed=true]{background:#34383e;color:#e8eaed}#__gust_comment_toolbar button:focus-visible{outline:2px solid #aeb5bf;outline-offset:2px}#__gust_comment_toolbar svg{display:block}#__gust_comment_toolbar [data-mode-title]{font-weight:600;color:#b9bec6;padding-left:8px;border-left:1px solid #484c52}#__gust_comments{position:fixed;right:16px;bottom:122px;z-index:2147483647;display:block;box-sizing:border-box;width:min(420px,calc(100vw - 32px));max-height:calc(100vh - 138px);min-height:0;overflow:auto;color-scheme:dark;background:#222427;color:#e8eaed;font:12px/1.5 system-ui,sans-serif;padding:10px 12px;border-radius:2px;border:1px solid #484c52;box-shadow:0 6px 18px #0006;white-space:normal;overflow-wrap:anywhere}#__gust_comments[hidden]{display:none}#__gust_comments button{font:inherit;cursor:pointer;margin:2px;padding:3px 7px}#__gust_comments textarea{box-sizing:border-box;width:100%%;min-height:70px;background:#292c30;color:#e8eaed;border:1px solid #484c52;padding:6px}#__gust_comments .__gust_comment_badge{display:inline-block;font-size:11px;font-weight:700}#__gust_comments .__gust_comment_badge_created{color:#fbbf24}#__gust_comments .__gust_comment_badge_submitted{color:#93c5fd}#__gust_comments .__gust_comment_badge_seen{color:#c4b5fd}#__gust_comments .__gust_comment_spinner{display:inline-block;width:9px;height:9px;margin-right:5px;border:2px solid #525252;border-top-color:#c4b5fd;border-radius:50%%;vertical-align:-2px;animation:__gust_comment_spin .9s linear infinite}@keyframes __gust_comment_spin{to{transform:rotate(360deg)}}@media (prefers-reduced-motion:reduce){#__gust_comments .__gust_comment_spinner{animation:none;border-color:#c4b5fd}}#__gust_comments .__gust_autosubmit{display:flex;align-items:center;gap:8px;cursor:pointer;font-size:11px;color:#b9bec6;margin-top:10px;padding-top:10px;border-top:1px solid #484c52}#__gust_comments .__gust_autosubmit[hidden]{display:none}#__gust_comments .__gust_autosubmit input[type=checkbox]{appearance:none;-webkit-appearance:none;flex:none;box-sizing:border-box;width:30px;height:17px;margin:0;padding:0;border-radius:99px;background:#292c30;border:1px solid #484c52;position:relative;cursor:pointer;transition:background .15s ease,border-color .15s ease}#__gust_comments .__gust_autosubmit input[type=checkbox]::after{content:'';position:absolute;top:1px;left:1px;width:13px;height:13px;border-radius:50%%;background:#b9bec6;transition:transform .15s ease,background .15s ease}#__gust_comments .__gust_autosubmit input[type=checkbox]:checked{background:#626870;border-color:#aeb5bf}#__gust_comments .__gust_autosubmit input[type=checkbox]:checked::after{transform:translateX(13px);background:#e8eaed}#__gust_comments .__gust_autosubmit input[type=checkbox]:focus-visible{outline:2px solid #aeb5bf;outline-offset:2px}#__gust_comments [data-poll-error]{color:#fca5a5;font-size:12px}.__gust_pin{border:0;background:transparent;padding:0;cursor:pointer;width:20px;height:20px;line-height:0;transform:scale(1.25)}.__gust_pin_count{position:absolute;left:50%%;top:50%%;transform:translate(-50%%,-50%%);display:grid;place-items:center;box-sizing:border-box;min-width:13px;height:13px;padding:0 4px;border-radius:999px;background:currentColor;box-shadow:0 0 0 2px #222427,0 1px 3px #0006;pointer-events:none}.__gust_pin_number{color:#fff;font:700 9px/1 system-ui,sans-serif}.__gust_pin_missing .__gust_pin_count{opacity:.65;box-shadow:0 0 0 2px #222427,0 0 0 3px currentColor;border:1px dashed #fff}.__gust_pin_created{color:#f59e0b}.__gust_pin_submitted{color:#60a5fa}.__gust_pin_seen{color:#a78bfa}.__gust_pin_review{color:#f472b6}.__gust_pin_unread::after{content:'';position:absolute;left:2px;right:2px;top:2px;bottom:2px;border:2px solid #ef4444;border-radius:50%%;animation:__gust_pin_ring 1.4s ease-out infinite}@keyframes __gust_pin_ring{0%%{transform:scale(.7);opacity:1}70%%{transform:scale(1.8);opacity:0}100%%{transform:scale(1.8);opacity:0}}@media (prefers-reduced-motion:reduce){.__gust_pin_unread::after{animation:none;transform:scale(1.15);opacity:1}}#__gust_comments .__gust_comment_row_review{border-left:3px solid #f472b6}#__gust_comments .__gust_comment_badge_review{color:#f9a8d4}#__gust_comments .__gust_comment_unread{display:inline-block;flex:none;width:7px;height:7px;border-radius:50%%;background:#ef4444;box-shadow:0 0 0 2px #ef444433}#__gust_comment_popover .__gust_popover_badge_review{color:#f9a8d4}#__gust_comment_popover .__gust_popover_replies{order:3;flex:0 1 auto;min-height:60px;display:flex;flex-direction:column;gap:6px;margin:0;padding:0 12px 12px;max-height:240px;overflow:auto}#__gust_comment_popover .__gust_popover_no_replies{color:#b9bec6;font-size:11px}#__gust_comment_popover .__gust_popover_reply_item{flex:none;padding:8px;border-radius:1px;background:#292c30;border:1px solid #484c52}#__gust_comment_popover .__gust_popover_reply_head{display:flex;align-items:center;gap:6px;margin-bottom:2px;font-size:10px}#__gust_comment_popover .__gust_popover_reply_author{font-weight:700}#__gust_comment_popover .__gust_popover_reply_author_agent{color:#e8eaed}#__gust_comment_popover .__gust_popover_reply_author_human{color:#cdd1d7}#__gust_comment_popover .__gust_popover_reply_time{margin-left:auto;color:#b9bec6}#__gust_comment_popover .__gust_popover_reply_text{white-space:pre-wrap;overflow-wrap:anywhere}#__gust_comment_popover .__gust_popover_replybox{order:4;flex:none;display:flex;gap:6px;align-items:flex-end;padding:10px 12px;border-top:1px solid #484c52}#__gust_comment_popover .__gust_popover_reply{flex:1;min-width:0;box-sizing:border-box;min-height:52px;max-height:140px;resize:vertical;padding:7px 9px;background:#292c30;color:#e8eaed;border:1px solid #626870;border-radius:1px;outline:none;font:12px/1.45 ui-monospace,SFMono-Regular,Menlo,monospace}#__gust_comment_popover .__gust_popover_reply:focus{outline:2px solid #aeb5bf;outline-offset:1px}.__gust_highlight{outline:3px solid #f59e0b!important;outline-offset:2px!important}html.__gust_selecting,html.__gust_selecting *{cursor:"+commentCursor+"!important}html.__gust_selecting #__gust_widget,html.__gust_selecting #__gust_widget *,html.__gust_selecting #__gust_comment_bubble,html.__gust_selecting #__gust_comment_unread_badge,html.__gust_selecting #__gust_toolbox,html.__gust_selecting #__gust_toolbox *,html.__gust_selecting #__gust_toolbox_panel,html.__gust_selecting #__gust_toolbox_panel *,html.__gust_selecting [data-gust-overlay],html.__gust_selecting [data-gust-overlay] *{cursor:auto!important}html.__gust_selecting #__gust_widget button,html.__gust_selecting #__gust_comment_bubble,html.__gust_selecting #__gust_comment_unread_badge,html.__gust_selecting #__gust_toolbox,html.__gust_selecting #__gust_toolbox *,html.__gust_selecting [data-gust-overlay] button{cursor:pointer!important}html.__gust_selecting #__gust_widget textarea,html.__gust_selecting [data-gust-overlay] textarea{cursor:text!important}html.__gust_selecting #__gust_comment_bubble *{cursor:pointer!important}html.__gust_selecting.__gust_ctrl #__gust_comment_bubble,html.__gust_selecting.__gust_ctrl #__gust_comment_bubble *{cursor:"+commentCursor+"!important}html.__gust_selecting :disabled,html.__gust_selecting [aria-disabled=true]{pointer-events:auto!important}";
    style.textContent += `+"`"+`

#__gust_comments .__gust_comments_header{display:flex;align-items:center;gap:8px;padding-bottom:8px;margin-bottom:8px;border-bottom:1px solid #484c52;color:#e8eaed;font-size:12px;font-weight:650;letter-spacing:.01em}
#__gust_comments .__gust_comments_count{display:inline-grid;place-items:center;min-width:17px;height:17px;padding:0 4px;box-sizing:border-box;border-radius:2px;background:#292c30;color:#b9bec6;font-size:10px;font-weight:600}
#__gust_comments .__gust_comments_count:empty{display:none}
#__gust_comments [data-close-comments]{margin:0 0 0 auto;padding:0 6px;border:0;border-radius:2px;background:transparent;color:inherit;font-size:20px;line-height:1.2}
#__gust_comments [data-close-comments]:hover{background:#34383e}
#__gust_comments [data-close-comments]:focus-visible{outline:2px solid #aeb5bf;outline-offset:2px}
#__gust_comments [data-submit]{margin:0 0 0 auto;padding:4px 9px;border:1px solid #484c52;border-radius:2px;background:#292c30;color:#e8eaed;font-size:11px;font-weight:600}
#__gust_comments [data-submit]:hover{background:#34383e;border-color:#aeb5bf}
#__gust_comments [data-submit]:disabled{opacity:.5;cursor:wait}
#__gust_comments [data-submit][hidden]{display:none}
#__gust_comments [data-submit-result]:not(:empty),#__gust_comments [data-poll-error]:not(:empty){display:block;margin:0 0 8px;font-size:11px}
#__gust_comments [data-comments]{display:grid;gap:0}
#__gust_comments .__gust_batch_group{margin:8px 0 0;border:1px solid #484c52;border-radius:2px;overflow:hidden}
#__gust_comments .__gust_batch_group_title{display:flex;align-items:center;gap:6px;padding:6px 8px;background:#292c30;border-bottom:1px solid #484c52;color:#b9bec6;font-size:11px;font-weight:600}
#__gust_comments .__gust_batch_group_threads{display:grid;gap:0}
#__gust_comments .__gust_comment_item{position:relative;display:flex;align-items:stretch;gap:0;margin:0;border:0;border-bottom:1px solid #484c5266;border-radius:0;background:transparent;overflow:hidden;transition:background .15s}
#__gust_comments .__gust_comment_item:hover{background:#292c30}
#__gust_comments .__gust_comment_item:focus-within{background:#292c30}
#__gust_comments .__gust_comment_row{display:block;flex:1;min-width:0;margin:0;box-sizing:border-box;width:100%%;padding:8px;text-align:left;border:0;border-radius:0;background:transparent;color:#e8eaed;font-size:12px;line-height:1.45}
#__gust_comments .__gust_comment_row:hover{background:transparent}
#__gust_comments .__gust_comment_row:focus-visible,#__gust_comments .__gust_remove_draft:focus-visible{outline:2px solid #aeb5bf;outline-offset:-2px}
#__gust_comments .__gust_comment_row_created,#__gust_comments .__gust_comment_row_submitted,#__gust_comments .__gust_comment_row_seen{border-left:2px solid transparent}
#__gust_comments .__gust_comment_row_created{border-left-color:#c88a38}
#__gust_comments .__gust_comment_row_submitted{border-left-color:#6698c2}
#__gust_comments .__gust_comment_row_seen{border-left-color:#a38ac8}
#__gust_comments .__gust_comment_text{display:-webkit-box;-webkit-box-orient:vertical;-webkit-line-clamp:3;overflow:hidden;overflow-wrap:anywhere;white-space:normal}
#__gust_comments .__gust_comment_meta{display:flex;align-items:center;gap:6px;min-width:0;margin-top:4px;color:#b9bec6;font-size:11px;line-height:1.3}
#__gust_comments .__gust_comment_url_icon{display:inline-flex;vertical-align:middle;width:14px;height:14px;margin-right:4px;color:#b9bec6}
#__gust_comments .__gust_comment_url_icon svg{display:block;width:100%%;height:100%%}
#__gust_comments .__gust_comment_badge{flex:none;font-size:10px;font-weight:600}
#__gust_comments .__gust_comment_path{min-width:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;direction:rtl;text-align:left}
#__gust_comments .__gust_comment_other_url{direction:ltr}
#__gust_comments .__gust_comment_missing{flex:none;color:#b9bec6}
#__gust_comments .__gust_comment_spinner{flex:none;width:7px;height:7px;margin:0;border-width:1.5px;vertical-align:middle}
#__gust_comments .__gust_remove_draft{align-self:center;margin:0 8px 0 0;padding:2px 5px;border:0;border-radius:2px;background:transparent;color:#b9bec6;font-size:18px;line-height:1}
#__gust_comments .__gust_remove_draft:hover{background:#502c2c;color:#ffb4a9}
#__gust_comments .__gust_comments_empty{padding:20px 8px;color:#b9bec6;font-size:12px;text-align:center}
#__gust_comments .__gust_done_summary{padding:8px;color:#b9bec6;font-size:11px;text-align:center}
#__gust_comment_popover{position:fixed;z-index:2147483647;display:flex;flex-direction:column;box-sizing:border-box;width:min(300px,calc(100vw - 24px));max-height:calc(100vh - 24px);overflow:auto;color-scheme:dark;background:#222427;color:#e8eaed;border:1px solid #484c52;border-radius:2px;box-shadow:0 6px 18px #0006;padding:0;font:13px/1.45 system-ui,sans-serif}
#__gust_comment_popover[hidden]{display:none}
#__gust_comment_popover .__gust_popover_head{display:flex;align-items:center;gap:8px;padding:8px 12px;border-bottom:1px solid #484c52;order:0}
#__gust_comment_popover .__gust_popover_badge{flex:none;font-size:11px;font-weight:700}
#__gust_comment_popover .__gust_popover_badge_created{color:#cdd1d7}
#__gust_comment_popover .__gust_popover_badge_submitted{color:#93c5fd}
#__gust_comment_popover .__gust_popover_badge_seen{color:#c4b5fd}
#__gust_comment_popover .__gust_popover_close{margin-left:auto;padding:2px 8px;border:0;border-radius:1px;background:transparent;color:#b9bec6;font:inherit;font-size:18px;line-height:1;cursor:pointer}
#__gust_comment_popover .__gust_popover_close:hover{color:#e8eaed;background:#34383e}
#__gust_comment_popover .__gust_popover_close:focus-visible{outline:2px solid #aeb5bf;outline-offset:2px}
#__gust_comment_popover .__gust_popover_text{order:2;flex:none;margin:0;padding:12px;white-space:pre-wrap;overflow-wrap:anywhere}
#__gust_comment_popover .__gust_popover_meta{order:1;flex:none;display:flex;align-items:center;flex-wrap:wrap;gap:6px;min-width:0;padding:9px 12px;background:#292c30;border-bottom:1px solid #484c52;color:#b9bec6;font-size:11px}
#__gust_comment_popover .__gust_popover_meta:before{content:"Selected element";flex-basis:100%%;font:600 10px/1.4 system-ui,sans-serif;letter-spacing:.04em;text-transform:uppercase}
#__gust_comment_popover .__gust_popover_path{display:flex;align-items:center;gap:5px;flex:1 1 auto;min-width:0;overflow:hidden;direction:ltr;text-align:left}
#__gust_comment_popover .__gust_popover_path_icon{display:inline-flex;flex:none;width:14px;height:14px;color:#b9bec6}
#__gust_comment_popover .__gust_popover_path_icon svg{display:block;width:100%%;height:100%%}
#__gust_comment_popover .__gust_popover_path_text{display:block;flex:1 1 auto;min-width:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;direction:rtl;text-align:left}
#__gust_comment_popover .__gust_popover_missing{flex:none;color:#b9bec6}
#__gust_comment_popover .__gust_popover_actions{order:5;flex:none;display:flex;flex-wrap:wrap;gap:6px;padding:10px 12px;border-top:1px solid #484c52}
#__gust_comment_popover .__gust_popover_action{padding:6px 9px;border:1px solid #626870;border-radius:1px;background:#292c30;color:#e8eaed;font:inherit;font-size:11px;font-weight:600;cursor:pointer}
#__gust_comment_popover .__gust_popover_action:hover{background:#34383e;border-color:#aeb5bf}
#__gust_comment_popover .__gust_popover_action:focus-visible{outline:2px solid #aeb5bf;outline-offset:2px}
#__gust_comment_popover .__gust_popover_send,#__gust_comment_popover .__gust_popover_resolve{background:#e8eaed;color:#222427}
#__gust_comment_popover .__gust_popover_send:hover,#__gust_comment_popover .__gust_popover_resolve:hover{background:#fff}
#__gust_comment_popover .__gust_popover_remove{margin-left:auto;border-color:#fca5a555;background:#3a2020;color:#ffb4a9}
#__gust_comment_popover .__gust_popover_remove:hover{background:#502c2c;border-color:#fca5a5}
#__gust_comment_popover .__gust_popover_remove:disabled{opacity:.6;cursor:wait}
#__gust_comment_popover .__gust_popover_error{order:6;flex:none;margin:0;padding:0 12px 10px;color:#ffb4a9;font-size:11px;overflow-wrap:anywhere}
#__gust_selected_path{position:fixed;bottom:16px;left:50%%;transform:translateX(-50%%);z-index:2147483646;box-sizing:border-box;width:max-content;max-width:calc(100vw - 24px);pointer-events:none;color:#e8eaed;text-align:center;font:12px/1.4 system-ui,sans-serif}
#__gust_selected_path[hidden]{display:none}
#__gust_selected_path .__gust_path_trail{display:flex;flex-wrap:wrap;align-items:center;justify-content:center;gap:5px;box-sizing:border-box;width:fit-content;max-width:100%%;margin:auto;padding:4px 7px;border:1px solid #484c52;border-radius:2px;background:#222427;font:11px/1.5 ui-monospace,SFMono-Regular,Menlo,monospace}
#__gust_selected_path .__gust_path_ancestor,#__gust_selected_path .__gust_path_separator{color:#b9bec6}
#__gust_selected_path .__gust_path_separator{color:#b9bec6}
#__gust_selected_path .__gust_path_current{color:#e8eaed;font-weight:700}
#__gust_selected_path .__gust_path_description{display:-webkit-box;-webkit-box-orient:vertical;-webkit-line-clamp:2;overflow:hidden;box-sizing:border-box;width:fit-content;max-width:100%%;margin:3px auto 0;padding:4px 7px;border:1px solid #484c52;border-radius:2px;background:#222427;color:#b9bec6;font-size:11px;overflow-wrap:anywhere}
/* Graphite controls; preserve semantic status and comment-state colors. */
#__gust_icons{display:flex;align-items:center;gap:4px}
#__gust_sound_icon{position:relative;width:16px;height:16px;color:#b9bec6;opacity:1;cursor:pointer;display:grid;place-items:center}
#__gust_sound_icon[hidden]{display:none}
#__gust_sound_icon svg{display:block;width:16px;height:16px}
#__gust_sound_icon:hover{color:#e8eaed}
#__gust_sound_icon:focus-visible{outline:2px solid #aeb5bf;outline-offset:2px;border-radius:2px}
#__gust_sound_button svg{width:20px;height:20px}
#__gust_icon{position:relative;flex:none;cursor:pointer;width:28px;height:28px;color:#b9bec6;opacity:1;border-radius:2px;transition:background .15s ease,color .15s ease,opacity .15s ease}
#__gust_icon svg{display:block;width:28px;height:28px}
#__gust_icon:hover,#__gust_icon.__gust_icon_offline,#__gust_icon.__gust_icon_failing{color:#e8eaed;opacity:1}
#__gust_icon.__gust_pinned{background:#34383e;color:#e8eaed}
#__gust_icon:focus-visible{outline:2px solid #aeb5bf;outline-offset:2px}
#__gust_icon::after{content:"";position:absolute;right:-2px;bottom:-2px;width:8px;height:8px;border:2px solid #b9bec6;border-radius:50%%;background:#222427;pointer-events:none}
#__gust_icon.__gust_icon_online::after{background:#22c55e;border-color:#222427}
#__gust_icon.__gust_icon_offline::after{background:#dc2626;border-color:#222427}
#__gust_icon.__gust_icon_failing::after{background:#f59e0b;border-color:#222427}
/* Bottom-right comment mode bubble. It stays in place and never opens a panel. */
#__gust_comment_bubble{position:fixed;right:14px;bottom:14px;z-index:2147483647;display:grid;place-items:center;box-sizing:border-box;width:40px;height:40px;padding:0;color-scheme:dark;color:#b9bec6;background:#222427;border:1px solid #484c52;border-radius:999px;box-shadow:0 6px 18px #0006;cursor:pointer;transition:background .18s ease,border-color .18s ease,color .18s ease}
#__gust_comment_bubble svg{display:block;width:22px;height:22px}
#__gust_comment_bubble:hover{background:#292c30;border-color:#aeb5bf;color:#e8eaed}
#__gust_comment_bubble[aria-pressed=true]{background:#34383e;border-color:#aeb5bf;color:#e8eaed}
#__gust_comment_bubble[aria-pressed=true]:hover{background:#40454c;border-color:#e8eaed;color:#e8eaed}
#__gust_comment_bubble:focus-visible{outline:2px solid #aeb5bf;outline-offset:2px}
@media (prefers-reduced-motion:reduce){#__gust_comment_bubble{transition:none}}
/* Page count sits above the add button; unread replies stack above it. */
#__gust_comment_page_count{position:fixed;right:21px;bottom:61px;z-index:2147483647;display:grid;place-items:center;box-sizing:border-box;min-width:24px;height:24px;padding:0 6px;color:#e8eaed;background:#222427;border:1px solid #484c52;border-radius:999px;box-shadow:0 6px 18px #0006;font:700 12px/1 system-ui,sans-serif;cursor:pointer}
#__gust_comment_page_count:hover,#__gust_comment_page_count[aria-expanded=true]{background:#292c30;border-color:#aeb5bf}
#__gust_comment_page_count:focus-visible{outline:2px solid #aeb5bf;outline-offset:2px}
#__gust_comment_page_count[hidden]{display:none}
.__gust_pin_batch .__gust_pin_count{box-shadow:0 0 0 2px #60a5fa,0 0 0 3px rgba(0,0,0,.55),0 1px 3px rgba(0,0,0,.5)}
#__gust_comments .__gust_comment_batch_pill{display:inline-block;padding:1px 6px;border:1px solid #3b82f6;border-radius:999px;background:#172554;color:#bfdbfe;font:700 10px/1.4 system-ui,sans-serif}
/* New-reply count is a separate action, so only this badge gets the red pulse. */
#__gust_comment_unread_badge{position:fixed;right:23px;bottom:92px;z-index:2147483647;display:grid;place-items:center;box-sizing:border-box;min-width:20px;height:20px;padding:0 5px;color-scheme:dark;color:#fff;background:#dc2626;border:1px solid #fecaca;border-radius:999px;box-shadow:0 0 0 2px #222427,0 6px 18px #0006;cursor:pointer;font:700 11px/1 system-ui,sans-serif;transition:background .18s ease,border-color .18s ease}
#__gust_comment_unread_badge[hidden]{display:none}
#__gust_comment_unread_badge:hover{background:#ef4444;border-color:#fee2e2;color:#fff}
#__gust_comment_unread_badge:focus-visible{outline:2px solid #aeb5bf;outline-offset:2px}
#__gust_comment_unread_badge::after{content:"";position:absolute;inset:-3px;border:2px solid #ef4444;border-radius:999px;pointer-events:none;animation:__gust_comment_unread_pulse 1.6s ease-out infinite}
@keyframes __gust_comment_unread_pulse{0%%{opacity:1;transform:scale(.9)}75%%,100%%{opacity:0;transform:scale(1.45)}}
@media (prefers-reduced-motion:reduce){#__gust_comment_unread_badge{transition:none}#__gust_comment_unread_badge::after{animation:none;opacity:.65;transform:scale(1)}}
/* Bottom bubble, hidden with its mount code below; kept for future features.
   On click it shapeshifts into the toolbox panel. */
#__gust_bubble{position:fixed;left:50%%;bottom:14px;z-index:2147483647;display:grid;place-items:center;box-sizing:border-box;width:40px;height:40px;padding:0;color-scheme:dark;color:#b9bec6;background:#222427;border:1px solid #484c52;border-radius:999px;box-shadow:0 6px 18px #0006;cursor:pointer;transform:translate(-50%%,0);transition:transform .18s ease,background .18s ease,border-color .18s ease,color .18s ease,width .2s ease,height .2s ease,border-radius .2s ease}
#__gust_bubble svg{display:block;width:22px;height:22px}
#__gust_bubble:hover{transform:translate(-50%%,-6px);background:#292c30;border-color:#aeb5bf;color:#e8eaed}
/* Toolbox panel: 10x wide, and as tall as one big icon plus padding/borders. */
#__gust_bubble.__gust_toolbox_open{width:min(400px,calc(100vw - 32px));height:90px;padding:12px 14px;border-radius:2px;color:#e8eaed}
#__gust_bubble.__gust_toolbox_open:hover{transform:translate(-50%%,0)}
#__gust_bubble.__gust_toolbox_open svg{width:64px;height:64px}
@media (prefers-reduced-motion:reduce){#__gust_bubble{transition:none}#__gust_bubble:hover,#__gust_bubble.__gust_toolbox_open:hover{transform:translate(-50%%,0)}}
#__gust_wind_button{margin-left:auto}
#__gust_wind_button svg{width:20px;height:20px}
#__gust_wind{position:fixed;inset:0;overflow:hidden;pointer-events:none!important;z-index:2147483645;opacity:.65;animation:__gust_wind_fade 11s ease-in-out both}
#__gust_wind *{pointer-events:none!important}
#__gust_wind svg{position:absolute;width:100%%;height:100%%;opacity:.65}
#__gust_wind path{fill:none;stroke:#f9bb71;stroke-width:2;stroke-linecap:round;animation:__gust_wind_stream 9s linear both}
#__gust_wind circle{fill:#fbd18e;filter:drop-shadow(0 0 6px #ed9a50);opacity:0}
#__gust_wind i{position:absolute;width:5px;height:5px;border-radius:50%%;background:#fbd18e;box-shadow:0 0 20px #ed9a50;animation-name:__gust_wind_wander;animation-timing-function:linear;animation-fill-mode:both}
@keyframes __gust_wind_fade{0%%{opacity:0}6%%,88%%{opacity:.65}100%%{opacity:0}}
@keyframes __gust_wind_stream{to{stroke-dashoffset:var(--gust-wind-end)}}
@keyframes __gust_wind_wander{0%%{transform:translate(-12vw,4vh) scale(.6);opacity:0}20%%,75%%{opacity:.9}100%%{transform:translate(40vw,-6vh) scale(1.1);opacity:0}}
#__gust_comment_toolbar button svg{width:20px;height:20px}
/* Toolbox disabled for now.
#__gust_toolbox{position:fixed;left:50%%;bottom:0;transform:translate(-50%%,11px);z-index:2147483647;display:grid;place-items:center;box-sizing:border-box;width:132px;height:36px;padding:4px;color-scheme:dark;background:#222427;border:1px solid #484c52;border-bottom:0;border-radius:2px 2px 0 0;box-shadow:0 6px 18px #0006;cursor:pointer;transition:transform .18s ease,background .18s ease,border-color .18s ease}
#__gust_toolbox:not(.__gust_toolbox_open):hover{transform:translate(-50%%,0)}
#__gust_toolbox:not(.__gust_toolbox_open):hover,#__gust_toolbox.__gust_toolbox_open{background:#292c30;border-color:#aeb5bf;box-shadow:0 6px 18px #0006}
#__gust_toolbox.__gust_toolbox_open{transform:translate(-50%%,calc(-1 * min(340px,42vh)))}
#__gust_toolbox:focus-visible{outline:2px solid #aeb5bf;outline-offset:2px}
#__gust_toolbox_handle{display:grid;place-items:center;width:100%%;height:100%%;color:#b9bec6;transition:color .15s ease}
#__gust_toolbox_handle svg{display:block;width:20px;height:20px}
#__gust_toolbox:not(.__gust_toolbox_open):hover #__gust_toolbox_handle,#__gust_toolbox.__gust_toolbox_open #__gust_toolbox_handle{color:#e8eaed}
#__gust_toolbox_panel{position:fixed;left:0;right:0;bottom:0;z-index:2147483646;box-sizing:border-box;height:min(340px,42vh);color-scheme:dark;background:#222427;border-top:1px solid #484c52;box-shadow:0 6px 18px #0006;transform:translateY(100%%);pointer-events:none;transition:transform .22s ease}
#__gust_toolbox_panel.__gust_toolbox_open{transform:translateY(0);pointer-events:auto}
*/
`+"`"+`;
    document.head.appendChild(style);
  }
  const widget = document.createElement("div");
  widget.id = "__gust_widget";
  gustWidget = widget;
  gustIcon = document.createElement("div");
  gustIcon.id = "__gust_icon";
  gustIcon.title = "Gust";
  gustIcon.setAttribute("role", "button");
  gustIcon.setAttribute("tabindex", "0");
  gustIcon.setAttribute("aria-label", "Toggle Gust development status");
  gustIcon.addEventListener("keydown", function(e){ if(e.key==="Enter"||e.key===" "){ e.preventDefault(); gustIcon.click(); } });
  gustIcon.innerHTML = gustMarkSvg;
  gustPanel = document.createElement("div");
  gustPanel.id = "__gust_panel";
  gustPanel.setAttribute("role", "region");
  gustPanel.setAttribute("aria-label", "Gust development status");
  const iconRow = document.createElement("div");
  iconRow.id = "__gust_icons";
  if (soundsOn) {
    soundIcon = document.createElement("div");
    soundIcon.id = "__gust_sound_icon";
    soundIcon.setAttribute("role", "button");
    soundIcon.setAttribute("tabindex", "0");
    soundIcon.addEventListener("click", function(e){ e.stopPropagation(); setSound(!soundEnabled); });
    soundIcon.addEventListener("keydown", function(e){ if(e.key==="Enter"||e.key===" "){ e.preventDefault(); setSound(!soundEnabled); } });
  }
  createToolbar();
  iconRow.appendChild(gustIcon);
  if (soundsOn) iconRow.appendChild(soundIcon);
  if (%t) { selecting=loadCommentMode(); batchMode=loadBatchMode(); createCommentUI(); startCommentRefresh(); }
  widget.appendChild(iconRow);
  widget.appendChild(gustPanel);
  applySoundIcon();
  gustPanel.appendChild(commentToolbar);
  widget.addEventListener("mouseenter", function(){ hovering = true; syncPanel(); });
  widget.addEventListener("mouseleave", function(){ hovering = false; syncPanel(); });
  gustIcon.addEventListener("click", function(e){ e.stopPropagation(); pinned = !pinned; savePinned(); syncPanel(); });
  document.body.appendChild(widget);
  pinned = loadPinned();
  applyIconState();
  syncPanel();
}
if (document.body) mountIcon(); else document.addEventListener("DOMContentLoaded", mountIcon, {once:true});
/* Bottom bubble hidden for now; kept for future features. It only shapeshifts
   into the toolbox, which is still disabled below, so nothing else needs it.
   Uncomment this block to bring the bubble back.
function mountBubble(){
  if (document.getElementById("__gust_bubble")) return;
  gustBubble = document.createElement("button");
  gustBubble.id = "__gust_bubble";
  gustBubble.type = "button";
  gustBubble.setAttribute("aria-expanded", "false");
  gustBubble.title = "Gust";
  gustBubble.innerHTML = gustMarkSvg;
  gustBubble.addEventListener("click", function(){ toggleToolbox(!gustBubble.classList.contains("__gust_toolbox_open")); });
  document.body.appendChild(gustBubble);
}
function toggleToolbox(open){
  if (!gustBubble) return;
  gustBubble.classList.toggle("__gust_toolbox_open", open);
  gustBubble.setAttribute("aria-expanded", String(open));
}
document.addEventListener("keydown", function(e){ if(e.key==="Escape"&&gustBubble&&gustBubble.classList.contains("__gust_toolbox_open")) toggleToolbox(false); });
if (document.body) mountBubble(); else document.addEventListener("DOMContentLoaded", mountBubble, {once:true});
*/
/* Toolbox disabled for now.
function mountToolbox(){
  if (document.getElementById("__gust_toolbox")) { gustToolbox = document.getElementById("__gust_toolbox"); gustToolboxPanel = document.getElementById("__gust_toolbox_panel"); return; }
  gustToolboxPanel = document.createElement("div");
  gustToolboxPanel.id = "__gust_toolbox_panel";
  gustToolbox = document.createElement("div");
  gustToolbox.id = "__gust_toolbox";
  gustToolbox.setAttribute("role", "button");
  gustToolbox.setAttribute("tabindex", "0");
  gustToolbox.setAttribute("aria-label", "Toolbox");
  gustToolbox.setAttribute("aria-expanded", "false");
  const handle = document.createElement("div");
  handle.id = "__gust_toolbox_handle";
  handle.setAttribute("aria-hidden", "true");
  handle.innerHTML = '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 256 256" aria-hidden="true"><rect width="256" height="256" fill="none"/><line x1="128" y1="216" x2="128" y2="40" fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="16"/><polyline points="56 112 128 40 200 112" fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="16"/></svg>';
  gustToolbox.appendChild(handle);
  function toggleToolbox(){
    toolboxOpen = !toolboxOpen;
    gustToolbox.classList.toggle("__gust_toolbox_open", toolboxOpen);
    gustToolboxPanel.classList.toggle("__gust_toolbox_open", toolboxOpen);
    gustToolbox.setAttribute("aria-expanded", String(toolboxOpen));
  }
  gustToolbox.addEventListener("click", function(e){ e.stopPropagation(); toggleToolbox(); });
  gustToolbox.addEventListener("keydown", function(e){ if(e.key==="Enter"||e.key===" "){ e.preventDefault(); toggleToolbox(); } });
  document.body.appendChild(gustToolboxPanel);
  document.body.appendChild(gustToolbox);
}
*/
function setDebug(enabled){
  const apply = function(){
    let style = document.getElementById("__gust_debug_style");
    if (!style) {
      style = document.createElement("style");
      style.id = "__gust_debug_style";
      style.textContent = ".gust-debug * { outline: 1px solid rgb(185 28 28 / 45%%); outline-offset: -1px; }.gust-debug *:nth-child(7n + 1) { outline-color: rgb(185 28 28 / 45%%); }.gust-debug *:nth-child(7n + 2) { outline-color: rgb(21 128 61 / 45%%); }.gust-debug *:nth-child(7n + 3) { outline-color: rgb(126 34 206 / 45%%); }.gust-debug *:nth-child(7n + 4) { outline-color: rgb(161 98 7 / 45%%); }.gust-debug *:nth-child(7n + 5) { outline-color: rgb(14 116 144 / 45%%); }.gust-debug *:nth-child(7n + 6) { outline-color: rgb(194 65 12 / 45%%); }.gust-debug *:nth-child(7n) { outline-color: rgb(29 78 216 / 45%%); }";
      document.head.appendChild(style);
    }
    document.body.classList.toggle("gust-debug", enabled);
  };
  if (document.body) apply(); else document.addEventListener("DOMContentLoaded", apply, {once:true});
}
function connect(){
  const proto = location.protocol === "https:" ? "wss:" : "ws:";
  const url = proto + "//" + location.host + "/__gust/ws";
  socket = new WebSocket(url);
  socket.onopen = function(){ retry = 250; connected = true; applyIconState(); };
  socket.onmessage = function(event){
    let msg;
    try { msg = JSON.parse(event.data); } catch (_) { return; }
    if (msg.type === "boot") { if(bootID&&bootID!==msg.bootId)restartPending=true; bootID=msg.bootId; return; }
    if (msg.type === "debug") { setDebug(msg.enabled === true); return; }
    if (msg.type === "notice") { failing = true; applyIconState(); refreshInfo(); return; }
    if (msg.type === "error") { failing = true; applyIconState(); refreshInfo(); showError(msg.message); return; }
    if (msg.type === "ready") { failing = false; applyIconState(); hideError(); if (typeof msg.at === "number") reloadedAt = msg.at; if (typeof msg.version === "number" && msg.version > lastVersion) lastVersion = msg.version; if(selfDev&&restartPending){restartPending=false;requestRefresh();} return; }
    if (msg.type === "reload") {
      if(selfDev&&restartPending){restartPending=false;requestRefresh();return;}
      failing = false; applyIconState();
      hideError();
      if (typeof msg.at === "number") reloadedAt = msg.at;
      if (typeof msg.version === "number" && msg.version > lastVersion) {
        lastVersion = msg.version;
        requestRefresh();
      }
    }
  };
  socket.onclose = function(){ connected = false; connectionAttempted = true; applyIconState(); setTimeout(connect, retry); retry = Math.min(retry * 2, 5000); };
  socket.onerror = function(){ try { socket.close(); } catch (_) {} };
}
connect();
})();</script>`, version, appPort, selfDev, commentAnchorV2, commentAnchorHints, soundsOn, soundMap(), commentsOn)
}

func injectHTMLResponse(resp *http.Response, version, appPort int, log *logger.Logger, commentsEnabled ...bool) error {
	if ok, reason := shouldInjectHTMLReason(resp); !ok {
		if log != nil {
			log.Verbosef("skipped HTML injection: %s", reason)
		}
		return nil
	}
	hadContentLength := resp.Header.Get("Content-Length") != ""

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()

	if bytes.Contains(body, []byte("__gust_reload")) {
		if log != nil {
			log.Verbosef("skipped HTML injection: marker already present")
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		if hadContentLength {
			resp.ContentLength = int64(len(body))
		} else {
			resp.ContentLength = -1
		}
		return nil
	}

	body = append(body, reloadScript(version, appPort, commentsEnabled...)...)
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if hadContentLength {
		resp.ContentLength = int64(len(body))
		resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	} else {
		resp.ContentLength = -1
		resp.Header.Set(flushNoLengthHeader, "1")
	}
	resp.Header.Del("ETag")
	resp.Header.Set("Cache-Control", "no-store")
	return nil
}

type flushNoLengthWriter struct {
	http.ResponseWriter
	flushed bool
}

func (w flushNoLengthWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *flushNoLengthWriter) WriteHeader(statusCode int) {
	if w.Header().Get(flushNoLengthHeader) == "1" {
		w.Header().Del(flushNoLengthHeader)
		w.ResponseWriter.WriteHeader(statusCode)
		w.flush()
		return
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *flushNoLengthWriter) Write(p []byte) (int, error) {
	if w.Header().Get(flushNoLengthHeader) == "1" {
		w.Header().Del(flushNoLengthHeader)
		w.flush()
	}
	return w.ResponseWriter.Write(p)
}

func (w *flushNoLengthWriter) flush() {
	if w.flushed {
		return
	}
	w.flushed = true
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func shouldInjectHTML(resp *http.Response) bool {
	ok, _ := shouldInjectHTMLReason(resp)
	return ok
}

func shouldInjectHTMLReason(resp *http.Response) (bool, string) {
	if resp == nil || resp.Request == nil {
		return false, "missing response request"
	}
	if resp.Request.Method == http.MethodHead {
		return false, "HEAD request"
	}
	if resp.Request.Header.Get("Range") != "" {
		return false, "range request"
	}
	if resp.StatusCode == http.StatusPartialContent {
		return false, "partial content response"
	}
	contentType := resp.Header.Get("Content-Type")
	lowerContentType := strings.ToLower(contentType)
	if strings.Contains(lowerContentType, "application/xhtml+xml") {
		return false, "xhtml content type"
	}
	if !strings.Contains(lowerContentType, "text/html") {
		return false, "non-html content type"
	}
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Disposition")), "attachment") {
		return false, "attachment response"
	}
	encoding := strings.TrimSpace(strings.ToLower(resp.Header.Get("Content-Encoding")))
	if encoding != "" && encoding != "identity" {
		return false, "encoded response"
	}
	return true, ""
}

type retryTransport struct {
	base     http.RoundTripper
	timeout  time.Duration
	interval time.Duration
}

func (t retryTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	deadline := time.Now().Add(t.timeout)
	var lastErr error
	for {
		attempt := r
		if r.GetBody != nil {
			body, err := r.GetBody()
			if err != nil {
				return nil, err
			}
			clone := r.Clone(r.Context())
			clone.Body = body
			attempt = clone
		}

		resp, err := base.RoundTrip(attempt)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if time.Now().Add(t.interval).After(deadline) {
			return nil, lastErr
		}
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(t.interval):
		}
	}
}
