package config

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLoad_Lookup(t *testing.T) {
	t.Setenv("SERVER_PRIVATE_KEY", "01")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PaymailDomain != "" || cfg.HandleCooldown != 30*24*time.Hour || cfg.LookupRatePerMin != 60 || cfg.TrustProxy || cfg.TrustedProxyHops != 1 || len(cfg.AdminIdentityKeys) != 0 {
		t.Errorf("defaults = %+v", cfg)
	}

	t.Setenv("PAYMAIL_DOMAIN", "Example.COM")
	if _, err = Load(); err == nil {
		t.Error("PAYMAIL_DOMAIN without PAYMAIL_HOST must fail")
	}

	t.Setenv("PAYMAIL_HOST", "https://mb.example.com/")
	t.Setenv("HANDLE_COOLDOWN_DAYS", "7")
	t.Setenv("ADMIN_IDENTITY_KEYS", " "+adminKeyA+" , "+strings.ToUpper(adminKeyB)+",")
	t.Setenv("LOOKUP_RATE_PER_MIN", "5")
	t.Setenv("TRUST_PROXY", "true")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PaymailDomain != "example.com" || cfg.PaymailHost != "https://mb.example.com" {
		t.Errorf("domain/host = %q %q", cfg.PaymailDomain, cfg.PaymailHost)
	}
	if cfg.HandleCooldown != 7*24*time.Hour || cfg.LookupRatePerMin != 5 || !cfg.TrustProxy {
		t.Errorf("cfg = %+v", cfg)
	}
	if len(cfg.AdminIdentityKeys) != 2 || cfg.AdminIdentityKeys[0] != adminKeyA || cfg.AdminIdentityKeys[1] != adminKeyB {
		t.Errorf("admins = %v", cfg.AdminIdentityKeys)
	}
}

// The limiter is the only control in front of the public routes, so a setting
// it cannot make sense of has to leave the limit on. Exactly zero is the one
// value that turns it off, and the README says so in those words.
func TestLoad_LookupRatePerMin(t *testing.T) {
	t.Setenv("SERVER_PRIVATE_KEY", "01")

	for _, c := range []struct {
		value string
		want  int
	}{
		{"5", 5},
		{"0", 0},
		{"-1", 60},
		{"-100", 60},
		{"off", 60},
		{"", 60},
	} {
		t.Setenv("LOOKUP_RATE_PER_MIN", c.value)
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.LookupRatePerMin != c.want {
			t.Errorf("LOOKUP_RATE_PER_MIN=%q gave %d, want %d", c.value, cfg.LookupRatePerMin, c.want)
		}
	}
}

// A hop count below one would count from the right end of a header the client
// controls outright, so it is read as one proxy rather than none.
func TestLoad_TrustedProxyHops(t *testing.T) {
	t.Setenv("SERVER_PRIVATE_KEY", "01")

	for _, c := range []struct {
		value string
		want  int
	}{
		{"2", 2},
		{"1", 1},
		{"0", 1},
		{"-3", 1},
		{"two", 1},
		{"", 1},
	} {
		t.Setenv("TRUSTED_PROXY_HOPS", c.value)
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.TrustedProxyHops != c.want {
			t.Errorf("TRUSTED_PROXY_HOPS=%q gave %d, want %d", c.value, cfg.TrustedProxyHops, c.want)
		}
	}
}

// Compressed public keys in the form BRC-104 identity keys take.
const (
	adminKeyA = "02aabbccddeeff00112233445566778899aabbccddeeff00112233445566778899"
	adminKeyB = "03112233445566778899aabbccddeeff112233445566778899aabbccddeeff1122"
)

func TestLoad_HandleCooldownClamp(t *testing.T) {
	t.Setenv("SERVER_PRIVATE_KEY", "01")

	for _, days := range []string{"200000", "9223372036854775807"} {
		t.Setenv("HANDLE_COOLDOWN_DAYS", days)
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.HandleCooldown <= 0 {
			t.Errorf("HANDLE_COOLDOWN_DAYS=%s: cooldown = %v, want positive", days, cfg.HandleCooldown)
		}
		if cfg.HandleCooldown != maxCooldownDays*24*time.Hour {
			t.Errorf("HANDLE_COOLDOWN_DAYS=%s: cooldown = %v, want clamped to %d days", days, cfg.HandleCooldown, maxCooldownDays)
		}
	}
}

// CLIENT_IP_HEADER is optional, trimmed, and validated as an HTTP header field
// name at load time — the same fail-fast treatment as ADMIN_IDENTITY_KEYS and
// PAYMAIL_DOMAIN, since anything else could never arrive as a header and would
// otherwise be a silently-ignored typo.
func TestLoad_ClientIPHeader(t *testing.T) {
	t.Setenv("SERVER_PRIVATE_KEY", "01")
	t.Setenv("CLIENT_IP_HEADER", "")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ClientIPHeader != "" {
		t.Errorf("default ClientIPHeader = %q, want empty", cfg.ClientIPHeader)
	}

	t.Setenv("CLIENT_IP_HEADER", "  CF-Connecting-IP  ")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ClientIPHeader != "CF-Connecting-IP" {
		t.Errorf("ClientIPHeader = %q, want CF-Connecting-IP", cfg.ClientIPHeader)
	}

	// Whitespace-only trims to empty, which is unset rather than a rejection.
	t.Setenv("CLIENT_IP_HEADER", "   ")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ClientIPHeader != "" {
		t.Errorf("whitespace-only ClientIPHeader = %q, want empty", cfg.ClientIPHeader)
	}

	for _, v := range []string{"CF Connecting IP", "CF:Connecting-IP", "CF/Connecting-IP", "\"CF-Connecting-IP\"", "CF,Connecting-IP"} {
		t.Setenv("CLIENT_IP_HEADER", v)
		if _, err := Load(); err == nil {
			t.Errorf("CLIENT_IP_HEADER=%q must be rejected", v)
		}
	}
}

func TestLoad_TrustProxyParsing(t *testing.T) {
	t.Setenv("SERVER_PRIVATE_KEY", "01")

	cases := map[string]bool{
		"true":   true,
		"TRUE":   true,
		"True":   true,
		" true ": true,
		"false":  false,
		"":       false,
		"yes":    false,
	}
	for v, want := range cases {
		t.Setenv("TRUST_PROXY", v)
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.TrustProxy != want {
			t.Errorf("TRUST_PROXY=%q: TrustProxy = %v, want %v", v, cfg.TrustProxy, want)
		}
	}
}

func TestLoad_PaymailDomainMustBeBare(t *testing.T) {
	t.Setenv("SERVER_PRIVATE_KEY", "01")
	t.Setenv("PAYMAIL_HOST", "https://mb.example.com")

	for _, domain := range []string{"https://Example.com/", "example.com:8080", "me@example.com", "example .com"} {
		t.Setenv("PAYMAIL_DOMAIN", domain)
		if _, err := Load(); err == nil {
			t.Errorf("PAYMAIL_DOMAIN=%q must be rejected", domain)
		}
	}

	t.Setenv("PAYMAIL_DOMAIN", "sub.Example.com")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PaymailDomain != "sub.example.com" {
		t.Errorf("domain = %q", cfg.PaymailDomain)
	}
}

// Defaults mirror the TS reference server's "standard" resource profile
// (config/resources.ts), so an unconfigured Go deployment pages the same way.
func TestLoad_ListMessagesDefaults(t *testing.T) {
	t.Setenv("SERVER_PRIVATE_KEY", "01")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListDefaultLimit != 1000 || cfg.ListMaxLimit != 1000 || cfg.ListMaxOffset != 100_000 || cfg.ListMaxResponseBytes != 8*1024*1024 {
		t.Errorf("list pagination defaults = %+v", cfg)
	}
}

func TestLoad_ListMessagesOverrides(t *testing.T) {
	t.Setenv("SERVER_PRIVATE_KEY", "01")
	t.Setenv("LIST_DEFAULT_LIMIT", "50")
	t.Setenv("LIST_MAX_LIMIT", "200")
	t.Setenv("LIST_MAX_OFFSET", "5000")
	t.Setenv("LIST_MAX_RESPONSE_BYTES", "1048576")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListDefaultLimit != 50 || cfg.ListMaxLimit != 200 || cfg.ListMaxOffset != 5000 || cfg.ListMaxResponseBytes != 1048576 {
		t.Errorf("list pagination overrides = %+v", cfg)
	}
}

// -1 means unlimited, mirroring the TS reference server's own resource knobs.
func TestLoad_ListMessagesUnlimited(t *testing.T) {
	t.Setenv("SERVER_PRIVATE_KEY", "01")
	for _, key := range []string{"LIST_MAX_LIMIT", "LIST_MAX_OFFSET", "LIST_MAX_RESPONSE_BYTES"} {
		t.Setenv(key, "-1")
	}

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListMaxLimit != -1 || cfg.ListMaxOffset != -1 || cfg.ListMaxResponseBytes != -1 {
		t.Errorf("unlimited overrides = %+v", cfg)
	}
}

func TestLoad_ListMessagesInvalid(t *testing.T) {
	t.Setenv("SERVER_PRIVATE_KEY", "01")

	for _, key := range []string{"LIST_DEFAULT_LIMIT", "LIST_MAX_LIMIT", "LIST_MAX_OFFSET", "LIST_MAX_RESPONSE_BYTES"} {
		for _, v := range []string{"0", "-2", "abc", "1.5"} {
			t.Setenv(key, v)
			if _, err := Load(); err == nil {
				t.Errorf("%s=%q must be rejected", key, v)
			}
			t.Setenv(key, "")
		}
	}
}

// A default above the max is a startup error, matching the TS reference
// server's own resources.ts check.
func TestLoad_ListDefaultLimitMustNotExceedMax(t *testing.T) {
	t.Setenv("SERVER_PRIVATE_KEY", "01")
	t.Setenv("LIST_DEFAULT_LIMIT", "2000")
	t.Setenv("LIST_MAX_LIMIT", "1000")

	if _, err := Load(); err == nil {
		t.Error("LIST_DEFAULT_LIMIT > LIST_MAX_LIMIT must be rejected")
	}

	// An unlimited max never conflicts with any default.
	t.Setenv("LIST_MAX_LIMIT", "-1")
	if _, err := Load(); err != nil {
		t.Errorf("LIST_MAX_LIMIT=-1 must accept any default, got %v", err)
	}
}

func TestLoad_AdminIdentityKeys(t *testing.T) {
	t.Setenv("SERVER_PRIVATE_KEY", "01")

	for _, keys := range []string{"02aa", "not-hex", adminKeyA + ",zz" + adminKeyB[2:], "04" + adminKeyA[2:]} {
		t.Setenv("ADMIN_IDENTITY_KEYS", keys)
		if _, err := Load(); err == nil {
			t.Errorf("ADMIN_IDENTITY_KEYS=%q must be rejected", keys)
		}
	}

	t.Setenv("ADMIN_IDENTITY_KEYS", adminKeyA+", "+strings.ToUpper(adminKeyA)+" ,"+adminKeyB)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.AdminIdentityKeys) != 2 || cfg.AdminIdentityKeys[0] != adminKeyA || cfg.AdminIdentityKeys[1] != adminKeyB {
		t.Errorf("admins = %v, want deduplicated pair", cfg.AdminIdentityKeys)
	}
}

func TestLoad_Purchases(t *testing.T) {
	t.Setenv("SERVER_PRIVATE_KEY", "01")
	for _, k := range []string{
		"HANDLE_PURCHASES_REQUIRED", "HANDLE_GRACE_DAYS", "PAYMAIL_DOMAIN", "PAYMAIL_HOST",
		"APPLE_ISSUER_ID", "APPLE_KEY_ID", "APPLE_PRIVATE_KEY", "APPLE_PRIVATE_KEY_PATH", "APPLE_BUNDLE_ID", "APPLE_ENVIRONMENTS",
		"GOOGLE_PLAY_PACKAGE_NAME", "GOOGLE_PLAY_SERVICE_ACCOUNT_JSON", "GOOGLE_PLAY_SERVICE_ACCOUNT_PATH",
		"GOOGLE_PLAY_ALLOW_TEST_PURCHASES", "GOOGLE_PUBSUB_AUDIENCE", "GOOGLE_PUBSUB_SERVICE_ACCOUNT",
	} {
		t.Setenv(k, "")
	}

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HandlePurchasesRequired || cfg.Apple.Configured() || cfg.Google.Configured() || cfg.HandleGrace != 14*24*time.Hour {
		t.Fatalf("defaults: %+v %+v %+v %v", cfg.HandlePurchasesRequired, cfg.Apple, cfg.Google, cfg.HandleGrace)
	}
	if len(cfg.Apple.Environments) != 1 || cfg.Apple.Environments[0] != "Production" {
		t.Fatalf("default Apple environments %v", cfg.Apple.Environments)
	}

	// Required with no store at all is refused rather than locking every
	// custom handle out.
	t.Setenv("PAYMAIL_DOMAIN", "example.com")
	t.Setenv("PAYMAIL_HOST", "https://mb.example.com")
	t.Setenv("HANDLE_PURCHASES_REQUIRED", "true")
	if _, loadErr := Load(); loadErr == nil || !strings.Contains(loadErr.Error(), "APPLE_BUNDLE_ID or GOOGLE_PLAY_PACKAGE_NAME") {
		t.Fatalf("required without stores: %v", loadErr)
	}

	// A half-configured store is refused.
	t.Setenv("APPLE_BUNDLE_ID", "org.bsvblockchain.wallet")
	if _, loadErr := Load(); loadErr == nil || !strings.Contains(loadErr.Error(), "APPLE_ISSUER_ID") {
		t.Fatalf("apple without key: %v", loadErr)
	}
	t.Setenv("APPLE_ISSUER_ID", "issuer")
	t.Setenv("APPLE_KEY_ID", "KEY")
	t.Setenv("APPLE_PRIVATE_KEY_PATH", "/secrets/AuthKey.p8")
	t.Setenv("APPLE_ENVIRONMENTS", "Production, Sandbox")
	t.Setenv("HANDLE_GRACE_DAYS", "3")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.HandlePurchasesRequired || !cfg.Apple.Configured() || cfg.HandleGrace != 3*24*time.Hour ||
		strings.Join(cfg.Apple.Environments, ",") != "Production,Sandbox" {
		t.Fatalf("apple config: %+v %v", cfg.Apple, cfg.HandleGrace)
	}

	t.Setenv("GOOGLE_PLAY_PACKAGE_NAME", "org.bsvblockchain.wallet")
	if _, loadErr := Load(); loadErr == nil || !strings.Contains(loadErr.Error(), "GOOGLE_PLAY_SERVICE_ACCOUNT") {
		t.Fatalf("google without credentials: %v", loadErr)
	}
	t.Setenv("GOOGLE_PLAY_SERVICE_ACCOUNT_PATH", "/secrets/play.json")
	if cfg, err = Load(); err != nil || !cfg.Google.Configured() {
		t.Fatalf("google config: %+v, %v", cfg.Google, err)
	}

	t.Setenv("APPLE_ENVIRONMENTS", "Staging")
	if _, loadErr := Load(); loadErr == nil {
		t.Fatal("unknown Apple environment accepted")
	}
	t.Setenv("APPLE_ENVIRONMENTS", "")

	t.Setenv("PAYMAIL_DOMAIN", "")
	if _, loadErr := Load(); loadErr == nil || !strings.Contains(loadErr.Error(), "PAYMAIL_DOMAIN") {
		t.Fatalf("required without the registry: %v", loadErr)
	}
}

// Live delivery is opt-in; its limits default to the TS "standard" profile and
// take -1 for no limit, like the LIST_* bounds.
func TestLoad_WebSockets(t *testing.T) {
	t.Setenv("SERVER_PRIVATE_KEY", "01")
	keys := []string{
		"WEBSOCKET_MAX_CONNECTIONS", "WEBSOCKET_MAX_CONNECTIONS_PER_IDENTITY", "WEBSOCKET_MAX_ROOMS_PER_CONNECTION",
		"WEBSOCKET_CONTROL_RATE_LIMIT", "WEBSOCKET_SEND_RATE_LIMIT", "WEBSOCKET_MAX_RECIPIENT_CONNECTIONS", "MAX_MESSAGE_BODY_BYTES",
	}
	values := func(c *Config) []int {
		return []int{
			c.WebSocketMaxConnections, c.WebSocketMaxConnectionsPerIdentity, c.WebSocketMaxRoomsPerConnection,
			c.WebSocketControlRateLimit, c.WebSocketSendRateLimit, c.WebSocketMaxRecipientConnections, c.MaxMessageBodyBytes,
		}
	}

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.EnableWebsockets {
		t.Error("ENABLE_WEBSOCKETS must default to off")
	}
	for i, want := range []int{1_000, 25, 128, 600, 300, 25, 1 << 20} {
		if got := values(cfg)[i]; got != want {
			t.Errorf("%s default = %d, want %d", keys[i], got, want)
		}
	}

	t.Setenv("ENABLE_WEBSOCKETS", "true")
	for i, k := range keys {
		t.Setenv(k, strconv.Itoa(i+1))
	}
	if cfg, err = Load(); err != nil {
		t.Fatal(err)
	}
	if !cfg.EnableWebsockets {
		t.Error("ENABLE_WEBSOCKETS=true ignored")
	}
	for i, k := range keys {
		if got := values(cfg)[i]; got != i+1 {
			t.Errorf("%s = %d, want %d", k, got, i+1)
		}
	}

	for _, k := range keys {
		t.Setenv(k, "-1")
	}
	if cfg, err = Load(); err != nil {
		t.Fatal(err)
	}
	for i, k := range keys {
		if got := values(cfg)[i]; got != -1 {
			t.Errorf("%s=-1 gave %d", k, got)
		}
	}

	for _, k := range keys {
		for _, v := range []string{"0", "-2", "abc", "1.5"} {
			t.Setenv(k, v)
			if _, err := Load(); err == nil {
				t.Errorf("%s=%q must be rejected", k, v)
			}
		}
		t.Setenv(k, "")
	}
}

func TestLoad_P2P(t *testing.T) {
	t.Setenv("SERVER_PRIVATE_KEY", "01")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.P2PEnabled() || cfg.P2PDestinationTTL != 24*time.Hour || cfg.P2PMaxSatoshis != 1000000000 || cfg.P2PRatePerMin != 120 {
		t.Errorf("defaults = %+v", cfg)
	}

	t.Setenv("P2P_RECEIVE_ENABLED", "true")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "P2P_RECEIVE_ENABLED requires PAYMAIL_DOMAIN") {
		t.Errorf("missing domain: err = %v", err)
	}

	t.Setenv("PAYMAIL_DOMAIN", "example.com")
	t.Setenv("PAYMAIL_HOST", "https://mb.example.com")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "P2P_RECEIVE_ENABLED requires BROADCASTER_URL") {
		t.Errorf("missing broadcaster: err = %v", err)
	}

	t.Setenv("BROADCASTER_URL", "http://x")
	if _, err = Load(); err == nil {
		t.Error("plain http to a remote host must fail")
	}

	t.Setenv("BROADCASTER_URL", "http://localhost:3000")
	if _, err = Load(); err != nil {
		t.Errorf("http localhost must load: %v", err)
	}

	t.Setenv("BROADCASTER_URL", "https://broadcast.bsvblockchain.tech/")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BroadcasterURL != "https://broadcast.bsvblockchain.tech" || !cfg.P2PEnabled() {
		t.Errorf("url = %q enabled = %v", cfg.BroadcasterURL, cfg.P2PEnabled())
	}

	t.Setenv("P2P_RECEIVE_ENABLED", "false")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.P2PEnabled() {
		t.Error("P2PEnabled must need P2P_RECEIVE_ENABLED")
	}
}

// The verifier and parent fetcher are hard-wired to mainnet, so enabling the
// rail on another network must fail at startup, not at the first payment.
func TestLoad_P2PMainnetOnly(t *testing.T) {
	t.Setenv("SERVER_PRIVATE_KEY", "01")
	t.Setenv("PAYMAIL_DOMAIN", "example.com")
	t.Setenv("PAYMAIL_HOST", "https://mb.example.com")
	t.Setenv("BROADCASTER_URL", "https://broadcast.bsvblockchain.tech")
	t.Setenv("P2P_RECEIVE_ENABLED", "true")

	for _, n := range []string{"testnet", "ttn", "tstn", "TestNet"} {
		t.Setenv("BSV_NETWORK", n)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "mainnet only") {
			t.Errorf("BSV_NETWORK=%s: err = %v, want a mainnet-only refusal", n, err)
		}
	}
	for _, n := range []string{"mainnet", "MAINNET", "main"} {
		t.Setenv("BSV_NETWORK", n)
		if _, err := Load(); err != nil {
			t.Errorf("BSV_NETWORK=%s: %v", n, err)
		}
	}
	// Off, the network is not this rail's business.
	t.Setenv("BSV_NETWORK", "testnet")
	t.Setenv("P2P_RECEIVE_ENABLED", "false")
	if _, err := Load(); err != nil {
		t.Errorf("rail off on testnet: %v", err)
	}
}

func TestLoad_P2PValues(t *testing.T) {
	t.Setenv("SERVER_PRIVATE_KEY", "01")
	t.Setenv("P2P_DESTINATION_TTL", "2h")
	t.Setenv("P2P_MAX_SATOSHIS", "500")
	t.Setenv("P2P_RATE_PER_MIN", "7")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.P2PDestinationTTL != 2*time.Hour || cfg.P2PMaxSatoshis != 500 || cfg.P2PRatePerMin != 7 {
		t.Errorf("cfg = %+v", cfg)
	}

	if cfg.P2PVerifyConcurrency != 4 {
		t.Errorf("verify concurrency default = %d, want 4", cfg.P2PVerifyConcurrency)
	}
	t.Setenv("P2P_VERIFY_CONCURRENCY", "2")
	if cfg, err = Load(); err != nil || cfg.P2PVerifyConcurrency != 2 {
		t.Errorf("verify concurrency 2 = %v, %v", cfg, err)
	}
	t.Setenv("P2P_VERIFY_CONCURRENCY", "0")
	if cfg, err = Load(); err != nil || cfg.P2PVerifyConcurrency != 4 {
		t.Errorf("verify concurrency 0 = %v, %v; want default 4", cfg, err)
	}

	t.Setenv("P2P_RATE_PER_MIN", "0")
	if cfg, err = Load(); err != nil || cfg.P2PRatePerMin != 120 {
		t.Errorf("rate 0 = %v, %v; want default 120", cfg, err)
	}
	t.Setenv("P2P_DESTINATION_TTL", "soon")
	if _, err = Load(); err == nil {
		t.Error("bad TTL must fail")
	}
	t.Setenv("P2P_DESTINATION_TTL", "")
	t.Setenv("P2P_MAX_SATOSHIS", "0")
	if _, err = Load(); err == nil {
		t.Error("zero cap must fail")
	}
}

func TestLoad_ChaintracksURL(t *testing.T) {
	t.Setenv("SERVER_PRIVATE_KEY", "01")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ChaintracksURL != "" {
		t.Errorf("default = %q, want unset", cfg.ChaintracksURL)
	}

	for _, bad := range []string{"http://chaintracks.example.com", "ftp://x", "not a url"} {
		t.Setenv("CHAINTRACKS_URL", bad)
		if _, err = Load(); err == nil || !strings.Contains(err.Error(), "CHAINTRACKS_URL") {
			t.Errorf("CHAINTRACKS_URL=%q: err = %v, want a refusal", bad, err)
		}
	}

	t.Setenv("CHAINTRACKS_URL", "http://localhost:8083")
	if _, err = Load(); err != nil {
		t.Errorf("http localhost must load: %v", err)
	}

	t.Setenv("CHAINTRACKS_URL", " https://broadcast.bsvblockchain.tech/chaintracks/ ")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ChaintracksURL != "https://broadcast.bsvblockchain.tech/chaintracks" {
		t.Errorf("url = %q", cfg.ChaintracksURL)
	}
}
