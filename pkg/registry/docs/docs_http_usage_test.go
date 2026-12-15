package docs

import (
	"bytes"
	"encoding/json"
	"hash/maphash"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

var testSecret = []byte(strings.Repeat("s", MinClientIDSecretBytes))

func mustTagger(t *testing.T, now time.Time) *ClientTagger {
	t.Helper()
	tg, err := NewClientTagger(testSecret, cfIP)
	require.NoError(t, err)
	tg.now = func() time.Time { return now }
	return tg
}

func reqFrom(ip, ua string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/v1/search?q=x", nil)
	if ip != "" {
		req.Header.Set(cfIP, ip)
	}
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	return req
}

func TestNewClientTagger_RejectsWeakConfig(t *testing.T) {
	_, err := NewClientTagger([]byte("short"), cfIP)
	require.Error(t, err)
	_, err = NewClientTagger(testSecret, " ")
	require.Error(t, err, "without a trusted header every client shares the edge address")
}

func TestClientTagger_StableWithinWeekRotatesAcrossWeeks(t *testing.T) {
	mon := time.Date(2026, 11, 9, 0, 0, 1, 0, time.UTC)
	sun := time.Date(2026, 11, 15, 23, 59, 59, 0, time.UTC)
	next := time.Date(2026, 11, 16, 0, 0, 1, 0, time.UTC)

	a := mustTagger(t, mon).ID(reqFrom("203.0.113.7", ""))
	require.Len(t, a, clientIDHexLen)
	require.NotContains(t, a, "203.0.113.7")
	require.Equal(t, a, mustTagger(t, sun).ID(reqFrom("203.0.113.7", "")), "same ISO week, same id")
	require.NotEqual(t, a, mustTagger(t, next).ID(reqFrom("203.0.113.7", "")), "new week, new id")
	require.NotEqual(t, a, mustTagger(t, mon).ID(reqFrom("203.0.113.8", "")), "different clients differ")
}

func TestClientTagger_SecretChangesID(t *testing.T) {
	now := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
	other, err := NewClientTagger([]byte(strings.Repeat("t", MinClientIDSecretBytes)), cfIP)
	require.NoError(t, err)
	other.now = func() time.Time { return now }
	require.NotEqual(t, mustTagger(t, now).ID(reqFrom("203.0.113.7", "")), other.ID(reqFrom("203.0.113.7", "")))
}

func TestClientTagger_GroupsIPv6By64AndFlagsMissingIP(t *testing.T) {
	tg := mustTagger(t, time.Now())
	require.Equal(t, tg.ID(reqFrom("2001:db8:1:2::1", "")), tg.ID(reqFrom("2001:db8:1:2::ffff", "")))
	require.Equal(t, unidentifiedClient, tg.ID(reqFrom("", "")))
}

func TestUserAgentFamily(t *testing.T) {
	for ua, want := range map[string]string{
		"":                       "none",
		"curl/8.7.1":             "curl",
		"python-requests/2.32.3": "python-requests",
		"python-httpx/0.27.0":    "python-httpx",
		"node":                   "node",
		"Go-http-client/2.0":     "go",
		"Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko; compatible; ChatGPT-User/1.0; +https://openai.com/bot)": "chatgpt-user",
		"Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko; compatible; ClaudeBot/1.0; +claudebot@anthropic.com)":   "claudebot",
		"Claude-User": "claude-user",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0 Safari/537.36": "browser",
		"acme-agent/0.1": "other",
	} {
		require.Equal(t, want, userAgentFamily(ua), ua)
	}
}

func TestCleanUserAgent(t *testing.T) {
	require.Equal(t, "evilforged", cleanUserAgent("evil\nforged"))
	require.LessOrEqual(t, len(cleanUserAgent(strings.Repeat("a", 500))), maxUserAgentLen)
}

func usageLogs(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &m))
		if m["msg"] == "docs search api" {
			out = append(out, m)
		}
	}
	return out
}

func TestSearchHandler_UsageLogCarriesClientFields(t *testing.T) {
	ctrl := gomock.NewController(t)
	m := NewMockDocsService(ctrl)
	m.EXPECT().GetDocsIndex().Return(searchTestIndex(), nil)
	m.EXPECT().ContentExcerpts(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[string]string{})

	var buf bytes.Buffer
	h := newSearchHandler(m, slog.New(slog.NewJSONHandler(&buf, nil)))
	h.clients = mustTagger(t, time.Now())

	req := httptest.NewRequest(http.MethodGet, "/v1/search?q=create+droplet+sk-secret", nil)
	req.Header.Set(cfIP, "203.0.113.7")
	req.Header.Set("User-Agent", "curl/8.7.1")
	h.ServeHTTP(httptest.NewRecorder(), req)

	logs := usageLogs(t, &buf)
	require.Len(t, logs, 1)
	l := logs[0]
	require.EqualValues(t, http.StatusOK, l["search_status"])
	require.Equal(t, "curl", l["search_client_type"])
	require.Equal(t, "curl/8.7.1", l["search_user_agent"])
	require.Len(t, l["search_client_id"], clientIDHexLen)
	require.Equal(t, false, l["zero_results"])
	require.Equal(t, "llms-index.json", l["search_index_source"])
	require.NotContains(t, buf.String(), "203.0.113.7", "raw IPs stay out of usage logs")
	require.NotContains(t, buf.String(), "sk-secret", "query text stays out of logs")
}

func TestSearchHandler_UsageLogCoversRejections(t *testing.T) {
	ctrl := gomock.NewController(t)
	var buf bytes.Buffer
	h := newSearchHandler(NewMockDocsService(ctrl), slog.New(slog.NewJSONHandler(&buf, nil)))

	for _, tt := range []struct {
		method, target string
		status         int
	}{
		{http.MethodGet, "/v1/search", http.StatusBadRequest},
		{http.MethodGet, "/v1/search?q=x&junk=1", http.StatusBadRequest},
		{http.MethodPost, "/v1/search?q=x", http.StatusMethodNotAllowed},
	} {
		doSearch(t, h, tt.method, tt.target)
	}
	doSearch(t, h, http.MethodOptions, "/v1/search")

	logs := usageLogs(t, &buf)
	require.Len(t, logs, 3, "preflights are not usage")
	require.EqualValues(t, http.StatusBadRequest, logs[0]["search_status"])
	require.Equal(t, "bad_request", logs[0]["search_error_id"])
	require.EqualValues(t, http.StatusMethodNotAllowed, logs[2]["search_status"])
	require.NotContains(t, logs[0], "search_client_id", "no tagger, no client_id")
}

func TestRateLimit_EnforceLogsRejectedRequests(t *testing.T) {
	ctrl := gomock.NewController(t)
	m := NewMockDocsService(ctrl)
	m.EXPECT().GetDocsIndex().Return(searchTestIndex(), nil).AnyTimes()
	m.EXPECT().ContentExcerpts(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[string]string{}).AnyTimes()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	h, err := RateLimit(newSearchHandler(m, logger), RateLimitConfig{Mode: RateLimitEnforce, RPS: 1, Burst: 1, TrustedIPHeader: cfIP}, logger)
	require.NoError(t, err)

	for range 3 {
		req := httptest.NewRequest(http.MethodGet, "/v1/search?q=droplet", nil)
		req.Header.Set(cfIP, "203.0.113.7")
		h.ServeHTTP(httptest.NewRecorder(), req)
	}

	logs := usageLogs(t, &buf)
	require.Len(t, logs, 2, "the 200 and the first 429; later 429s inside rejectLogInterval are folded into a count")
	require.EqualValues(t, http.StatusOK, logs[0]["search_status"])
	require.EqualValues(t, http.StatusTooManyRequests, logs[1]["search_status"])
	require.Equal(t, "too_many_requests", logs[1]["search_error_id"])
}

func TestRateLimit_ShadowModeDoesNotLog429Usage(t *testing.T) {
	ctrl := gomock.NewController(t)
	m := NewMockDocsService(ctrl)
	m.EXPECT().GetDocsIndex().Return(searchTestIndex(), nil).AnyTimes()
	m.EXPECT().ContentExcerpts(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[string]string{}).AnyTimes()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	rl := newRateLimiter(RateLimitConfig{Mode: RateLimitShadow, RPS: 1, Burst: 1, TrustedIPHeader: cfIP}, logger)
	now := time.Unix(1_700_000_000, 0)
	rl.now = func() time.Time { return now }
	h := rl.wrap(newSearchHandler(m, logger))

	hitReq := func() {
		req := httptest.NewRequest(http.MethodGet, "/v1/search?q=droplet", nil)
		req.Header.Set(cfIP, "203.0.113.7")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
	}

	// Burst past limit, then advance past rejectLogInterval and send an allowed request.
	hitReq()
	hitReq()
	hitReq()
	now = now.Add(rejectLogInterval + time.Second)
	hitReq()

	for _, l := range usageLogs(t, &buf) {
		require.EqualValues(t, http.StatusOK, l["search_status"], "shadow mode must not log synthetic 429 usage lines")
	}
}

func TestRateLimit_EnforceFlushesTrailingPendingInUsageLog(t *testing.T) {
	ctrl := gomock.NewController(t)
	m := NewMockDocsService(ctrl)
	m.EXPECT().GetDocsIndex().Return(searchTestIndex(), nil).AnyTimes()
	m.EXPECT().ContentExcerpts(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[string]string{}).AnyTimes()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	rl := newRateLimiter(RateLimitConfig{Mode: RateLimitEnforce, RPS: 1, Burst: 1, TrustedIPHeader: cfIP}, logger)
	now := time.Unix(1_700_000_000, 0)
	rl.now = func() time.Time { return now }
	h := rl.wrap(newSearchHandler(m, logger))

	send := func() int {
		req := httptest.NewRequest(http.MethodGet, "/v1/search?q=droplet", nil)
		req.Header.Set(cfIP, "203.0.113.7")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	require.Equal(t, http.StatusOK, send())
	for range 4 {
		require.Equal(t, http.StatusTooManyRequests, send())
	}
	// After cooldown, an allowed request flushes the 3 trailing rejections.
	now = now.Add(rejectLogInterval + time.Second)
	require.Equal(t, http.StatusOK, send())

	var total429 int
	for _, l := range usageLogs(t, &buf) {
		if l["search_status"] == float64(http.StatusTooManyRequests) {
			if c, ok := l["search_rejected_count"].(float64); ok {
				total429 += int(c)
			} else {
				total429++
			}
		}
	}
	require.Equal(t, 4, total429, "all 4 rejected requests should be accounted for across usage logs")
}

func TestRateLimit_EnforceLogsEvictedPendingInUsageLog(t *testing.T) {
	ctrl := gomock.NewController(t)
	m := NewMockDocsService(ctrl)
	m.EXPECT().GetDocsIndex().Return(searchTestIndex(), nil).AnyTimes()
	m.EXPECT().ContentExcerpts(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[string]string{}).AnyTimes()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	rl := newRateLimiter(RateLimitConfig{
		Mode:            RateLimitEnforce,
		RPS:             1,
		Burst:           1,
		MaxClients:      limiterShards, // 1 bucket per shard
		IdleTTL:         time.Minute,
		TrustedIPHeader: cfIP,
	}, logger)
	now := time.Unix(1_700_000_000, 0)
	rl.now = func() time.Time { return now }
	h := rl.wrap(newSearchHandler(m, logger))

	sendFrom := func(ip string) int {
		req := httptest.NewRequest(http.MethodGet, "/v1/search?q=droplet", nil)
		req.Header.Set(cfIP, ip)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	firstIP := "203.0.113.7"
	require.Equal(t, http.StatusOK, sendFrom(firstIP))
	for range 4 {
		require.Equal(t, http.StatusTooManyRequests, sendFrom(firstIP))
	}

	// Find another IP that hashes to firstIP's shard to trigger deterministic eviction.
	targetShard := maphash.String(rl.seed, firstIP) % limiterShards
	var peerIP string
	for i := 1; i <= 254; i++ {
		for j := 1; j <= 254 && peerIP == ""; j++ {
			cand := "198.51." + strconv.Itoa(i) + "." + strconv.Itoa(j)
			if maphash.String(rl.seed, cand)%limiterShards == targetShard {
				peerIP = cand
			}
		}
		if peerIP != "" {
			break
		}
	}
	require.NotEmpty(t, peerIP)
	require.Equal(t, http.StatusOK, sendFrom(peerIP))

	var total429 int
	var sawEvictFlush bool
	for _, l := range usageLogs(t, &buf) {
		if l["search_status"] == float64(http.StatusTooManyRequests) {
			if l["search_rejected_flush"] == "evict" {
				sawEvictFlush = true
			}
			if c, ok := l["search_rejected_count"].(float64); ok {
				total429 += int(c)
			} else {
				total429++
			}
		}
	}
	require.True(t, sawEvictFlush, "eviction flush log must carry search_rejected_flush=evict")
	require.Equal(t, 4, total429, "evicting a bucket with pending 429s must flush them into usage logs")
}

func TestRateLimit_EnforceLogsPeriodicSweepPendingInUsageLog(t *testing.T) {
	ctrl := gomock.NewController(t)
	m := NewMockDocsService(ctrl)
	m.EXPECT().GetDocsIndex().Return(searchTestIndex(), nil).AnyTimes()
	m.EXPECT().ContentExcerpts(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[string]string{}).AnyTimes()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	rl := newRateLimiter(RateLimitConfig{
		Mode:            RateLimitEnforce,
		RPS:             1,
		Burst:           1,
		IdleTTL:         10 * time.Minute,
		TrustedIPHeader: cfIP,
	}, logger)
	now := time.Unix(1_700_000_000, 0)
	rl.now = func() time.Time { return now }
	h := rl.wrap(newSearchHandler(m, logger))

	sendFrom := func(ip string) int {
		req := httptest.NewRequest(http.MethodGet, "/v1/search?q=droplet", nil)
		req.Header.Set(cfIP, ip)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	firstIP := "203.0.113.7"
	require.Equal(t, http.StatusOK, sendFrom(firstIP))
	for range 110 {
		require.Equal(t, http.StatusTooManyRequests, sendFrom(firstIP))
	}

	targetShard := maphash.String(rl.seed, firstIP) % limiterShards
	var peerIP string
	for i := 1; i <= 254; i++ {
		for j := 1; j <= 254 && peerIP == ""; j++ {
			cand := "198.51." + strconv.Itoa(i) + "." + strconv.Itoa(j)
			if maphash.String(rl.seed, cand)%limiterShards == targetShard {
				peerIP = cand
			}
		}
		if peerIP != "" {
			break
		}
	}
	require.NotEmpty(t, peerIP)

	now = now.Add(time.Minute + time.Second)
	require.Equal(t, http.StatusOK, sendFrom(peerIP))

	var total429 int
	var sawSweepFlush bool
	for _, l := range usageLogs(t, &buf) {
		if l["search_status"] == float64(http.StatusTooManyRequests) {
			require.Contains(t, l, "duration_ms")
			if l["search_rejected_flush"] == "sweep" {
				sawSweepFlush = true
			}
			if c, ok := l["search_rejected_count"].(float64); ok {
				total429 += int(c)
			} else {
				total429++
			}
		}
	}
	require.True(t, sawSweepFlush, "sweep flush log must carry search_rejected_flush=sweep")
	require.Equal(t, 110, total429, "all 110 rejected requests must be logged after the periodic sweep")
}
