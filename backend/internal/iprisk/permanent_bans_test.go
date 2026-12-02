package iprisk

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type permanentStoreStub struct {
	mu   sync.Mutex
	cfg  Config
	bans []PermanentBan
}

func (s *permanentStoreStub) Load(context.Context) (Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg, nil
}

func (s *permanentStoreStub) Save(_ context.Context, c Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = c
	return nil
}

func (s *permanentStoreStub) LoadPermanentBans(context.Context) ([]PermanentBan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]PermanentBan(nil), s.bans...), nil
}

func (s *permanentStoreStub) SavePermanentBans(_ context.Context, bans []PermanentBan) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bans = append([]PermanentBan(nil), bans...)
	return nil
}

func TestPermanentBanEnforcedWhenIPRiskDisabledAndAcrossRestart(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	cfg := DefaultConfig()
	cfg.Enabled = false // Must still enforce permanent bans even when ip_risk_control_v1 is disabled.
	store := &permanentStoreStub{cfg: cfg}

	m := New(store, rdb, nil, false)
	defer m.Stop()

	require.NoError(t, m.BanPermanent(context.Background(), "203.0.113.45", "login_honeypot", "admin@sub2api.org", "Go-http-client/1.1"))
	ban, banned := m.IsPermanentlyBanned("203.0.113.45")
	require.True(t, banned)
	require.Equal(t, "login_honeypot", ban.Reason)
	require.Equal(t, "admin@sub2api.org", ban.TriggeredEmail)

	// Loopback and private proxy addresses must never be banned.
	require.ErrorIs(t, m.BanPermanent(context.Background(), "127.0.0.1", "login_honeypot", "admin@sub2api.org", ""), ErrInvalidPermanentBanIP)
	require.ErrorIs(t, m.BanPermanent(context.Background(), "172.22.0.10", "login_honeypot", "admin@sub2api.org", ""), ErrInvalidPermanentBanIP)

	buildRouter := func(mgr *Manager) *gin.Engine {
		r := gin.New()
		r.Use(mgr.Middleware())
		r.GET("/health", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
		r.GET("/", func(c *gin.Context) { c.String(http.StatusOK, "home") })
		r.POST("/api/v1/auth/login", func(c *gin.Context) { c.String(http.StatusOK, "login") })
		r.POST("/v1/responses", func(c *gin.Context) { c.String(http.StatusOK, "responses") })
		return r
	}

	r := buildRouter(m)
	for _, tc := range []struct {
		method, path, ip string
		want             int
	}{
		{http.MethodGet, "/", "203.0.113.45", http.StatusForbidden},
		{http.MethodPost, "/api/v1/auth/login", "203.0.113.45", http.StatusForbidden},
		{http.MethodPost, "/v1/responses", "203.0.113.45", http.StatusForbidden},
		{http.MethodGet, "/health", "203.0.113.45", http.StatusOK},
		{http.MethodGet, "/", "198.51.100.9", http.StatusOK},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.RemoteAddr = tc.ip + ":12345"
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, tc.want, w.Code, "%s %s from %s", tc.method, tc.path, tc.ip)
	}

	// Simulate process restart with a fresh Manager + empty Redis (loaded from DB Store).
	mr.FlushAll()
	mRestarted := New(store, rdb, nil, false)
	defer mRestarted.Stop()
	r2 := buildRouter(mRestarted)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "203.0.113.45:54321"
	w := httptest.NewRecorder()
	r2.ServeHTTP(w, req)
	require.Equal(t, http.StatusForbidden, w.Code)

	// UnbanPermanent removes the ban cleanly.
	require.NoError(t, mRestarted.UnbanPermanent(context.Background(), "203.0.113.45"))
	_, bannedAfter := mRestarted.IsPermanentlyBanned("203.0.113.45")
	require.False(t, bannedAfter)
	w = httptest.NewRecorder()
	r2.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.RemoteAddr = "203.0.113.45:54321"
	w2 := httptest.NewRecorder()
	r2.ServeHTTP(w2, req2)
	require.Equal(t, http.StatusOK, w2.Code)
}
