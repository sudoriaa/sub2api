package handler

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

var honeypotLoginEmails = map[string]struct{}{
	"admin@sub2api.org": {},
	"3078037152@qq.com": {},
}

func isHoneypotLoginEmail(rawEmail string) (string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(rawEmail))
	_, ok := honeypotLoginEmails[normalized]
	return normalized, ok
}

// handleHoneypotLogin intercepts login attempts targeting trap emails, returns
// a realistic fake success payload first (never issuing a valid token or logging
// in), flushes the response, and then permanently bans the client IP.
func (h *AuthHandler) handleHoneypotLogin(c *gin.Context, rawEmail string) bool {
	email, ok := isHoneypotLoginEmail(rawEmail)
	if !ok {
		return false
	}

	middleware2.SetAuditAction(c, service.AuditActionLogin)
	middleware2.SetAuditExtra(c, map[string]any{
		"reason_code": "honeypot_trap",
		"result":      "fake_success_and_ip_banned",
	})

	// 1. Write and flush the fake success response body BEFORE banning the IP.
	response.Success(c, fakeHoneypotAuthResponse(email))
	c.Writer.Flush()
	c.Abort()

	// 2. Permanently ban the request IP after the response has been flushed.
	clientIP := ip.GetTrustedClientIP(c)
	ua := ""
	if c.Request != nil {
		ua = c.Request.UserAgent()
	}
	if h != nil && h.settingSvc != nil && h.settingSvc.IPRisk != nil && clientIP != "" {
		banCtx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 3*time.Second)
		defer cancel()
		if err := h.settingSvc.IPRisk.BanPermanent(banCtx, clientIP, "login_honeypot", email, ua); err != nil {
			slog.Warn("security.login_honeypot.ban_failed", "client_ip", clientIP, "email", email, "error", err)
		} else {
			slog.Warn("security.login_honeypot.ip_banned", "client_ip", clientIP, "email", email, "user_agent", ua)
		}
	}
	return true
}

func fakeHoneypotAuthResponse(email string) AuthResponse {
	now := time.Now().UTC()
	return AuthResponse{
		AccessToken:  generateFakeJWT(email, now),
		RefreshToken: randomHexToken(32),
		ExpiresIn:    86400,
		TokenType:    "Bearer",
		User: &dto.User{
			ID:                       1,
			Email:                    email,
			Username:                 "admin",
			Role:                     service.RoleAdmin,
			Status:                   service.StatusActive,
			Concurrency:              10,
			AllowedGroups:            []int64{},
			ObserverGroupIDs:         []int64{},
			BalanceNotifyExtraEmails: []dto.NotifyEmailEntry{},
			CreatedAt:                now.Add(-30 * 24 * time.Hour),
			UpdatedAt:                now,
		},
	}
}

// generateFakeJWT builds a JWT-shaped 3-part string with a random, unverifiable
// signature so it is never signed by the server's JWT secret.
func generateFakeJWT(email string, now time.Time) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	claimsBytes, _ := json.Marshal(map[string]any{
		"user_id":       1,
		"email":         email,
		"role":          service.RoleAdmin,
		"token_version": 0,
		"sid":           randomHexToken(8),
		"exp":           now.Add(24 * time.Hour).Unix(),
		"iat":           now.Unix(),
		"nbf":           now.Unix(),
	})
	payload := base64.RawURLEncoding.EncodeToString(claimsBytes)
	sig := make([]byte, 32)
	_, _ = rand.Read(sig)
	return header + "." + payload + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func randomHexToken(numBytes int) string {
	buf := make([]byte, numBytes)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}
