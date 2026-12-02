package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/iprisk"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type honeypotSettingRepo struct {
	mu     sync.Mutex
	values map[string]string
}

func (r *honeypotSettingRepo) Get(_ context.Context, key string) (*service.Setting, error) {
	val, err := r.GetValue(context.Background(), key)
	if err != nil {
		return nil, err
	}
	return &service.Setting{Key: key, Value: val}, nil
}

func (r *honeypotSettingRepo) GetValue(_ context.Context, key string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	val, ok := r.values[key]
	if !ok {
		return "", service.ErrSettingNotFound
	}
	return val, nil
}

func (r *honeypotSettingRepo) Set(_ context.Context, key, value string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.values == nil {
		r.values = make(map[string]string)
	}
	r.values[key] = value
	return nil
}

func (r *honeypotSettingRepo) GetMultiple(context.Context, []string) (map[string]string, error) {
	return map[string]string{}, nil
}

func (r *honeypotSettingRepo) SetMultiple(context.Context, map[string]string) error { return nil }
func (r *honeypotSettingRepo) GetAll(context.Context) (map[string]string, error) {
	return map[string]string{}, nil
}
func (r *honeypotSettingRepo) Delete(context.Context, string) error { return nil }

type honeypotUserRepo struct {
	service.UserRepository
	getByEmailCalls int
}

func (r *honeypotUserRepo) GetByEmail(context.Context, string) (*service.User, error) {
	r.getByEmailCalls++
	return nil, service.ErrUserNotFound
}

// flushOrderSpyWriter verifies that the fake 200 response body is written and
// flushed BEFORE BanPermanent is invoked.
type flushOrderSpyWriter struct {
	*httptest.ResponseRecorder
	flushedBeforeBan bool
	onFlush          func()
}

func (w *flushOrderSpyWriter) Flush() {
	if w.onFlush != nil {
		w.onFlush()
	}
	w.ResponseRecorder.Flush()
}

func TestLoginHoneypot_FakeSuccessFirstThenPermanentBan(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, trapEmail := range []string{"admin@sub2api.org", "Admin@Sub2API.ORG", "3078037152@QQ.COM"} {
		t.Run(trapEmail, func(t *testing.T) {
			mr := miniredis.RunT(t)
			rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
			defer func() { _ = rdb.Close() }()

			cfg := &config.Config{
				JWT: config.JWTConfig{
					Secret:     "real-server-jwt-secret-must-not-sign-fake-token",
					ExpireHour: 24,
				},
			}
			repo := &honeypotSettingRepo{values: map[string]string{}}
			settingSvc := service.NewSettingService(repo, cfg)
			settingSvc.IPRisk = iprisk.New(settingSvc.IPRiskStore(), rdb, nil, false)
			defer settingSvc.IPRisk.Stop()

			userRepo := &honeypotUserRepo{}
			authSvc := service.NewAuthService(nil, userRepo, nil, nil, cfg, settingSvc, nil, nil, nil, nil, nil, nil, nil)
			h := NewAuthHandler(cfg, authSvc, nil, settingSvc, nil, nil, nil, nil)

			router := gin.New()
			router.Use(settingSvc.IPRisk.Middleware())
			router.POST("/api/v1/auth/login", h.Login)
			router.GET("/", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

			attackerIP := "45.39.199.221"
			rec := httptest.NewRecorder()
			var bannedDuringFlush bool
			spy := &flushOrderSpyWriter{
				ResponseRecorder: rec,
				onFlush: func() {
					_, bannedDuringFlush = settingSvc.IPRisk.IsPermanentlyBanned(attackerIP)
				},
			}

			c, _ := gin.CreateTestContext(spy)
			body := `{"email":"` + trapEmail + `","password":"wrong-password"}`
			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("User-Agent", "Go-http-client/1.1")
			req.RemoteAddr = attackerIP + ":44321"
			c.Request = req

			h.Login(c)

			// 1. Fake 200 success was written and flushed BEFORE banning.
			require.False(t, bannedDuringFlush, "response must be flushed before banning IP")
			require.Equal(t, http.StatusOK, rec.Code)

			var envelope struct {
				Code    int          `json:"code"`
				Message string       `json:"message"`
				Data    AuthResponse `json:"data"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &envelope))
			require.Equal(t, 0, envelope.Code)
			require.Equal(t, "success", envelope.Message)
			require.NotEmpty(t, envelope.Data.AccessToken)
			require.NotEmpty(t, envelope.Data.RefreshToken)
			require.Equal(t, "Bearer", envelope.Data.TokenType)
			require.NotNil(t, envelope.Data.User)
			require.Equal(t, strings.ToLower(strings.TrimSpace(trapEmail)), envelope.Data.User.Email)

			// 2. Real auth/user DB was never touched and fake JWT MUST fail real validation.
			require.Zero(t, userRepo.getByEmailCalls)
			_, err := authSvc.ValidateToken(envelope.Data.AccessToken)
			require.Error(t, err, "fake honeypot JWT must never pass real JWT verification")

			// 3. Attacker IP is now permanently banned and blocked on all subsequent requests.
			ban, banned := settingSvc.IPRisk.IsPermanentlyBanned(attackerIP)
			require.True(t, banned)
			require.Equal(t, "login_honeypot", ban.Reason)

			for _, path := range []string{"/", "/api/v1/auth/login"} {
				method := http.MethodGet
				var rbody *strings.Reader
				if path == "/api/v1/auth/login" {
					method = http.MethodPost
					rbody = strings.NewReader(`{"email":"sudoria@foxmail.com","password":"x"}`)
				} else {
					rbody = strings.NewReader("")
				}
				nextReq := httptest.NewRequest(method, path, rbody)
				nextReq.RemoteAddr = attackerIP + ":44322"
				w := httptest.NewRecorder()
				router.ServeHTTP(w, nextReq)
				require.Equal(t, http.StatusForbidden, w.Code, "banned IP must be rejected on %s", path)
			}
		})
	}
}
