package service

import (
	"net/http"
	"testing"
)

// TestClassifyProbeFailureStatus 验证状态码诊断分类复用 F3 的映射档位，
// 但 2xx 归 http_2xx_but_invalid（非 recovered_2xx）。
func TestClassifyProbeFailureStatus(t *testing.T) {
	cases := []struct {
		name   string
		status int
		want   probeFailureClass
	}{
		{"2xx_200", 200, probeFailureHTTP2xxButInvalid},
		{"2xx_201", 201, probeFailureHTTP2xxButInvalid},
		{"2xx_299", 299, probeFailureHTTP2xxButInvalid},
		{"401", http.StatusUnauthorized, probeFailureHTTP401},
		{"402", http.StatusPaymentRequired, probeFailureHTTP402},
		{"403", http.StatusForbidden, probeFailureHTTP403},
		{"429", http.StatusTooManyRequests, probeFailureHTTP429},
		{"5xx_500", 500, probeFailureHTTP5xx},
		{"5xx_502", http.StatusBadGateway, probeFailureHTTP5xx},
		{"5xx_599", 599, probeFailureHTTP5xx},
		{"3xx_301", http.StatusMovedPermanently, probeFailureHTTPOther},
		{"4xx_400", http.StatusBadRequest, probeFailureHTTPOther},
		{"4xx_418", http.StatusTeapot, probeFailureHTTPOther},
		{"zero", 0, probeFailureHTTPOther},
		{"negative", -1, probeFailureHTTPOther},
		{"over_599", 600, probeFailureHTTPOther},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyProbeFailureStatus(tc.status); got != tc.want {
				t.Fatalf("classifyProbeFailureStatus(%d) = %q, want %q", tc.status, got, tc.want)
			}
		})
	}
}

// TestProbeFailureClassConstants 锁定诊断分类字面值：只表达状态码/阶段语义，
// 不承载响应体、文案或 key。
func TestProbeFailureClassConstants(t *testing.T) {
	cases := []struct {
		got  probeFailureClass
		want string
	}{
		{probeFailureHTTP2xxButInvalid, "http_2xx_but_invalid"},
		{probeFailureHTTP401, "http_401"},
		{probeFailureHTTP402, "http_402"},
		{probeFailureHTTP403, "http_403"},
		{probeFailureHTTP429, "http_429"},
		{probeFailureHTTP5xx, "http_5xx"},
		{probeFailureHTTPOther, "http_other"},
		{probeFailureTransportError, "transport_error"},
		{probeFailureNoModel, "no_model"},
		{probeFailureBuildError, "build_error"},
		{probeFailureInvalidURL, "invalid_url"},
	}
	seen := make(map[probeFailureClass]bool, len(cases))
	for _, tc := range cases {
		if string(tc.got) != tc.want {
			t.Fatalf("constant = %q, want %q", tc.got, tc.want)
		}
		if seen[tc.got] {
			t.Fatalf("duplicate probe failure class %q", tc.got)
		}
		seen[tc.got] = true
	}
}

// TestClassifyF3ProbeStatusUnchanged 锁定既有 F3 分类逐字行为，尤其是
// 2xx→recovered_2xx 仍驱动清停调，不得被 A 行改动影响。
func TestClassifyF3ProbeStatusUnchanged(t *testing.T) {
	cases := []struct {
		name   string
		status int
		want   f3ProbeResponseClass
		lit    string
	}{
		{"2xx_200", 200, f3ProbeRecovered2xx, "recovered_2xx"},
		{"2xx_299", 299, f3ProbeRecovered2xx, "recovered_2xx"},
		{"401", http.StatusUnauthorized, f3ProbeAuth401, "auth_401"},
		{"402", http.StatusPaymentRequired, f3ProbeQuota402, "quota_402"},
		{"403", http.StatusForbidden, f3ProbeStill403, "still_403"},
		{"429", http.StatusTooManyRequests, f3ProbeRate429, "rate_429"},
		{"5xx_500", 500, f3ProbeTransient, "transient_retry"},
		{"5xx_599", 599, f3ProbeTransient, "transient_retry"},
		{"3xx", http.StatusMovedPermanently, f3ProbeUnclassified, "unclassified"},
		{"4xx_418", http.StatusTeapot, f3ProbeUnclassified, "unclassified"},
		{"zero", 0, f3ProbeUnclassified, "unclassified"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyF3ProbeStatus(tc.status)
			if got != tc.want || string(got) != tc.lit {
				t.Fatalf("classifyF3ProbeStatus(%d) = %q, want %q", tc.status, got, tc.lit)
			}
		})
	}
}

// TestNormalizeProbeDiagnosticEnum 验证 mode/kind 白名单归一化：已知值归一到自身，
// 未知值（含大小写变体、带凭据内容）一律 unknown 且绝不原样透传输入。
func TestNormalizeProbeDiagnosticEnum(t *testing.T) {
	known := []string{
		"echo", "noecho", "overload", "transient", "unavailable",
		"quota", "actual", "both",
	}
	for _, in := range known {
		t.Run("known_"+in, func(t *testing.T) {
			if got := normalizeProbeDiagnosticEnum(in); got != in {
				t.Fatalf("normalizeProbeDiagnosticEnum(%q) = %q, want %q", in, got, in)
			}
		})
	}

	unknown := []string{
		"", "ECHO", "Echo", " echo", "echo ", "quota ",
		"api_key=sk-secret", "Bearer abc123", "token:supersecret",
		"\x00echo", "unclassified", "recovered_2xx",
	}
	for _, in := range unknown {
		t.Run("unknown", func(t *testing.T) {
			got := normalizeProbeDiagnosticEnum(in)
			if got != probeDiagnosticUnknown {
				t.Fatalf("normalizeProbeDiagnosticEnum(%q) = %q, want %q", in, got, probeDiagnosticUnknown)
			}
			if got == in {
				t.Fatalf("input %q leaked through normalization", in)
			}
		})
	}
}
