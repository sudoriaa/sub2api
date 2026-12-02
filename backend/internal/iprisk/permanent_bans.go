package iprisk

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// PermanentBanSettingKey stores permanent honeypot IP bans in the settings repository.
const PermanentBanSettingKey = "ip_risk_permanent_bans_v1"

const permanentBansRedisKey = redisPrefix + "permanent_bans"

// ErrInvalidPermanentBanIP indicates an IP address that cannot be permanently banned
// (invalid, loopback, link-local, unspecified, or private/proxy address).
var ErrInvalidPermanentBanIP = errors.New("invalid or non-public IP address for permanent ban")

// PermanentBan represents a persisted permanent IP ban entry.
type PermanentBan struct {
	Network        string `json:"network"`
	Reason         string `json:"reason"`
	TriggeredEmail string `json:"triggered_email,omitempty"`
	UserAgent      string `json:"user_agent,omitempty"`
	CreatedAt      int64  `json:"created_at"`
}

// PermanentBanStore persists permanent IP bans independently of ip_risk_control_v1 config.
type PermanentBanStore interface {
	LoadPermanentBans(context.Context) ([]PermanentBan, error)
	SavePermanentBans(context.Context, []PermanentBan) error
}

type permanentBanSnapshot struct {
	exact map[netip.Addr]PermanentBan
	cidrs []permanentBanPrefix
}

type permanentBanPrefix struct {
	prefix netip.Prefix
	ban    PermanentBan
}

func buildPermanentBanSnapshot(bans []PermanentBan) *permanentBanSnapshot {
	snap := &permanentBanSnapshot{
		exact: make(map[netip.Addr]PermanentBan, len(bans)),
	}
	for _, ban := range bans {
		prefix, err := ParseNetwork(ban.Network)
		if err != nil {
			continue
		}
		ban.Network = prefix.String()
		if prefix.Bits() == prefix.Addr().BitLen() {
			snap.exact[prefix.Addr().Unmap()] = ban
			continue
		}
		snap.cidrs = append(snap.cidrs, permanentBanPrefix{prefix: prefix, ban: ban})
	}
	return snap
}

func (s *permanentBanSnapshot) match(addr netip.Addr) (PermanentBan, bool) {
	if s == nil || !addr.IsValid() {
		return PermanentBan{}, false
	}
	addr = addr.Unmap()
	if ban, ok := s.exact[addr]; ok {
		return ban, true
	}
	for _, entry := range s.cidrs {
		if entry.prefix.Contains(addr) {
			return entry.ban, true
		}
	}
	return PermanentBan{}, false
}

func (s *permanentBanSnapshot) list() []PermanentBan {
	if s == nil {
		return nil
	}
	out := make([]PermanentBan, 0, len(s.exact)+len(s.cidrs))
	for _, ban := range s.exact {
		out = append(out, ban)
	}
	for _, entry := range s.cidrs {
		out = append(out, entry.ban)
	}
	slices.SortFunc(out, func(a, b PermanentBan) int {
		if a.CreatedAt != b.CreatedAt {
			if a.CreatedAt > b.CreatedAt {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Network, b.Network)
	})
	return out
}

func isBannablePublicAddr(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	return addr.IsGlobalUnicast() && !addr.IsPrivate() && !addr.IsLoopback() && !addr.IsLinkLocalUnicast() && !addr.IsUnspecified()
}

func mergePermanentBans(sources ...[]PermanentBan) []PermanentBan {
	merged := make(map[string]PermanentBan)
	for _, list := range sources {
		for _, ban := range list {
			prefix, err := ParseNetwork(ban.Network)
			if err != nil {
				continue
			}
			ban.Network = prefix.String()
			existing, ok := merged[ban.Network]
			if !ok || (ban.CreatedAt > 0 && (existing.CreatedAt == 0 || ban.CreatedAt < existing.CreatedAt)) {
				merged[ban.Network] = ban
			}
		}
	}
	out := make([]PermanentBan, 0, len(merged))
	for _, ban := range merged {
		out = append(out, ban)
	}
	slices.SortFunc(out, func(a, b PermanentBan) int {
		if a.CreatedAt != b.CreatedAt {
			if a.CreatedAt > b.CreatedAt {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Network, b.Network)
	})
	return out
}

func (m *Manager) isPermanentlyBannedAddr(addr netip.Addr) (PermanentBan, bool) {
	if m == nil {
		return PermanentBan{}, false
	}
	return m.permanent.Load().match(addr)
}

// IsPermanentlyBanned checks whether rawIP is currently in the permanent ban set.
func (m *Manager) IsPermanentlyBanned(rawIP string) (PermanentBan, bool) {
	addr, err := netip.ParseAddr(strings.TrimSpace(rawIP))
	if err != nil || addr.Zone() != "" {
		return PermanentBan{}, false
	}
	return m.isPermanentlyBannedAddr(addr.Unmap())
}

// BanPermanent permanently bans the given client IP in memory, Redis, and the persistent store.
func (m *Manager) BanPermanent(ctx context.Context, rawIP, reason, triggeredEmail, userAgent string) error {
	if m == nil {
		return nil
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(rawIP))
	if err != nil || !isBannablePublicAddr(addr) {
		return ErrInvalidPermanentBanIP
	}
	addr = addr.Unmap()
	prefix := netip.PrefixFrom(addr, addr.BitLen()).Masked()
	reason = cleanText(strings.TrimSpace(reason), 64)
	if reason == "" {
		reason = "permanent_ban"
	}
	ban := PermanentBan{
		Network:        prefix.String(),
		Reason:         reason,
		TriggeredEmail: cleanText(strings.TrimSpace(triggeredEmail), 255),
		UserAgent:      cleanText(strings.TrimSpace(userAgent), 512),
		CreatedAt:      time.Now().Unix(),
	}

	m.permMu.Lock()
	current := m.permanent.Load().list()
	updated := mergePermanentBans(current, []PermanentBan{ban})
	m.permanent.Store(buildPermanentBanSnapshot(updated))
	m.permMu.Unlock()

	if m.redis != nil {
		if raw, marshalErr := json.Marshal(ban); marshalErr == nil {
			_ = m.riskRedis(ctx, func(budget context.Context) error {
				return m.redis.HSetNX(budget, permanentBansRedisKey, ban.Network, string(raw)).Err()
			})
		}
	}

	if store, ok := m.store.(PermanentBanStore); ok {
		m.saveMu.Lock()
		defer m.saveMu.Unlock()
		stored, loadErr := store.LoadPermanentBans(ctx)
		if loadErr == nil {
			updated = mergePermanentBans(stored, []PermanentBan{ban})
		}
		if saveErr := store.SavePermanentBans(ctx, updated); saveErr != nil {
			return saveErr
		}
		m.permMu.Lock()
		m.permanent.Store(buildPermanentBanSnapshot(mergePermanentBans(m.permanent.Load().list(), updated)))
		m.permMu.Unlock()
	}
	return nil
}

// PermanentBans returns all active permanent bans.
func (m *Manager) PermanentBans(ctx context.Context) ([]PermanentBan, error) {
	if m == nil {
		return nil, nil
	}
	m.refreshPermanentBans(ctx)
	return m.permanent.Load().list(), nil
}

// UnbanPermanent removes a network from permanent bans across memory, Redis, and store.
func (m *Manager) UnbanPermanent(ctx context.Context, raw string) error {
	if m == nil {
		return nil
	}
	prefix, err := ParseNetwork(raw)
	if err != nil {
		return err
	}
	network := prefix.String()

	filterOut := func(items []PermanentBan) []PermanentBan {
		out := make([]PermanentBan, 0, len(items))
		for _, item := range items {
			if p, parseErr := ParseNetwork(item.Network); parseErr == nil && p.String() == network {
				continue
			}
			out = append(out, item)
		}
		return out
	}

	m.permMu.Lock()
	m.permanent.Store(buildPermanentBanSnapshot(filterOut(m.permanent.Load().list())))
	m.permMu.Unlock()

	if m.redis != nil {
		if err := m.riskRedis(ctx, func(budget context.Context) error {
			return m.redis.HDel(budget, permanentBansRedisKey, network).Err()
		}); err != nil && !errors.Is(err, redis.Nil) {
			return err
		}
	}

	if store, ok := m.store.(PermanentBanStore); ok {
		m.saveMu.Lock()
		defer m.saveMu.Unlock()
		stored, loadErr := store.LoadPermanentBans(ctx)
		if loadErr != nil {
			return loadErr
		}
		filtered := filterOut(stored)
		if saveErr := store.SavePermanentBans(ctx, filtered); saveErr != nil {
			return saveErr
		}
		m.permMu.Lock()
		m.permanent.Store(buildPermanentBanSnapshot(filtered))
		m.permMu.Unlock()
	}
	return nil
}

func (m *Manager) refreshPermanentBans(ctx context.Context) {
	if m == nil {
		return
	}
	var fromStore []PermanentBan
	var storeLoaded bool
	if store, ok := m.store.(PermanentBanStore); ok {
		if loaded, err := store.LoadPermanentBans(ctx); err == nil {
			fromStore = loaded
			storeLoaded = true
		}
	}
	var fromRedis []PermanentBan
	var redisLoaded bool
	if m.redis != nil {
		_ = m.riskRedis(ctx, func(budget context.Context) error {
			entries, err := m.redis.HGetAll(budget, permanentBansRedisKey).Result()
			if err != nil {
				return err
			}
			redisLoaded = true
			for _, raw := range entries {
				var ban PermanentBan
				if json.Unmarshal([]byte(raw), &ban) == nil {
					fromRedis = append(fromRedis, ban)
				}
			}
			return nil
		})
	}
	if !storeLoaded && !redisLoaded {
		return
	}
	merged := mergePermanentBans(fromStore, fromRedis)
	m.permMu.Lock()
	m.permanent.Store(buildPermanentBanSnapshot(merged))
	m.permMu.Unlock()
}
