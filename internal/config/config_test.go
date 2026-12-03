package config

import (
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const coloExample = `
[daemon]
drift_file = "/var/db/carillon/drift"
control    = "/var/run/carillon/carillon.sock"
keys       = "/usr/local/etc/carillon/keys"

[[server]]
name     = "home"
address  = "10.9.0.1:123"
key      = 1
leap_trust = true
prefer   = true
iburst   = true
poll_min = 4
poll_max = 6

[[server]]
name    = "pool-a"
address = "0.pool.ntp.org"
[[server]]
name    = "pool-b"
address = "1.pool.ntp.org"
[[server]]
name    = "pool-c"
address = "2.pool.ntp.org"

[serve]
listen         = ["0.0.0.0:123", "[::]:123"]
allow          = ["0.0.0.0/0", "::/0"]
deny           = ["192.0.2.0/24"]
require_key    = { "203.0.113.7/32" = 1 }
rate_limit_pps = 4
rate_burst     = 8
max_clients    = 262144
recv_buffer    = 4194304
kod            = false

[monitor]
listen = "127.0.0.1:9123"
id = "twocom"
name = "Twocom"
roles = ["colo", "ntp-pool"]

[stats]
dir = "/var/db/carillon/stats"

[discipline]
min_survivors = 1
holdover_max  = 3600
max_slew_ppm  = 500

[step]
threshold = 0.5
limit     = 3
`

func TestParseFull(t *testing.T) {
	cfg, err := Parse([]byte(coloExample))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := Validate(cfg); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if cfg.Daemon.Keys != "/usr/local/etc/carillon/keys" || cfg.Daemon.LogLevel != "info" {
		t.Fatalf("daemon: %+v", cfg.Daemon)
	}
	if len(cfg.Servers) != 4 {
		t.Fatalf("servers: %d", len(cfg.Servers))
	}
	home := cfg.Servers[0]
	if home.Name != "home" || home.Key != 1 || !home.Prefer || !home.IBurst || home.PollMin != 4 || home.PollMax != 6 {
		t.Fatalf("home: %+v", home)
	}
	if cfg.Servers[1].PollMin != DefaultPollMin || cfg.Servers[1].PollMax != DefaultPollMax {
		t.Fatalf("pool-a defaults: %+v", cfg.Servers[1])
	}
	if !cfg.Serve.Enabled() || len(cfg.Serve.Listen) != 2 || cfg.Serve.RateLimitPPS != 4 || cfg.Serve.RateBurst != 8 || cfg.Serve.KoD {
		t.Fatalf("serve: %+v", cfg.Serve)
	}
	if !cfg.Monitor.Enabled() || cfg.Monitor.ID != "twocom" || len(cfg.Monitor.Roles) != 2 {
		t.Fatalf("monitor: %+v", cfg.Monitor)
	}
	if got := cfg.MonitorListenAddr(); got != netip.MustParseAddrPort("127.0.0.1:9123") {
		t.Fatalf("monitor listen: %v", got)
	}
	if got := cfg.MonitorPrefixes(); len(got) != 2 || got[0] != netip.MustParsePrefix("127.0.0.0/8") {
		t.Fatalf("monitor allow: %v", got)
	}
	if !cfg.Stats.Enabled() || cfg.Stats.Dir != "/var/db/carillon/stats" {
		t.Fatalf("stats: %+v", cfg.Stats)
	}
	allow, deny, require := cfg.ServePrefixes()
	if len(allow) != 2 || len(deny) != 1 || require[netip.MustParsePrefix("203.0.113.7/32")] != 1 {
		t.Fatalf("parsed ACL: allow=%v deny=%v require=%v", allow, deny, require)
	}
	if got := cfg.ServeListenAddrs(); len(got) != 2 || got[0] != netip.MustParseAddrPort("0.0.0.0:123") {
		t.Fatalf("listen addrs: %v", got)
	}
	// Scalar tables keep defaults the document omitted.
	if cfg.Step.Panic != 1000 || cfg.Step.PanicAtStartup {
		t.Fatalf("step defaults not preserved: %+v", cfg.Step)
	}
	if cfg.Discipline.HoldoverMax != 3600 || cfg.Discipline.PreferGrace != 40 {
		t.Fatalf("discipline: %+v", cfg.Discipline)
	}
}

func TestParsePPSRefclock(t *testing.T) {
	cfg, err := Parse([]byte(`
[leap]
acquire = "nist"
[[refclock]]
name = "pps0"
type = "pps"
device = "/dev/pps0"
offset = 0.000001
prefer = true
`))
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Refclocks) != 1 {
		t.Fatalf("refclocks: %+v", cfg.Refclocks)
	}
	r := cfg.Refclocks[0]
	if r.Edge != "assert" || r.PollMin != 4 || r.PollMax != 7 || r.LockJitter != 200e-6 || !r.Prefer {
		t.Fatalf("defaults: %+v", r)
	}
}

func TestParseGPSRefclock(t *testing.T) {
	cfg, err := Parse([]byte(`
[leap]
acquire = "nist"
[[refclock]]
name = "roof"
type = "gps"
device = "/dev/ttyS0"
pps = "/dev/pps0"
pps_offset = 0.000001
nmea_offset = 0.15
sentences = ["ZDA"]
prefer = true
`))
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(cfg); err != nil {
		t.Fatal(err)
	}
	r := cfg.Refclocks[0]
	if r.Baud != 9600 || r.PPSEdge != "assert" || r.PollMin != 4 || r.PollMax != 7 {
		t.Fatalf("GPS defaults: %+v", r)
	}
	if got := r.SourceNames(); len(got) != 2 || got[0] != "roof/nmea" || got[1] != "roof/pps" {
		t.Fatalf("logical names: %v", got)
	}

	nmeaOnly, err := Parse([]byte(`
[leap]
acquire = "nist"
[[refclock]]
name = "gps"
type = "gps"
device = "/dev/ttyS0"
`))
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(nmeaOnly); err != nil {
		t.Fatal(err)
	}
	if nmeaOnly.Refclocks[0].PPS != "none" || nmeaOnly.Refclocks[0].HasPPS() {
		t.Fatalf("NMEA-only defaults: %+v", nmeaOnly.Refclocks[0])
	}
}

func TestParseGPSUBloxBaud(t *testing.T) {
	cfg, err := Parse([]byte(`
[leap]
acquire = "nist"
[[refclock]]
name = "gps"
type = "gps"
device = "/dev/ttyS0"
receiver = "ublox"
default_baud = 9600
baud = 38400
`))
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(cfg); err != nil {
		t.Fatal(err)
	}
	r := cfg.Refclocks[0]
	if r.Receiver != "ublox" || r.DefaultBaud != 9600 || r.Baud != 38400 {
		t.Fatalf("u-blox baud configuration: %+v", r)
	}
}

func TestParseUnknownKey(t *testing.T) {
	_, err := Parse([]byte("[daemon]\nlog_levle = \"info\"\n[[server]]\naddress = \"a\"\n"))
	if err == nil {
		t.Fatal("expected error for unknown key")
	}
	if !strings.Contains(err.Error(), "log_levle") {
		t.Fatalf("error does not name the key: %v", err)
	}
	_, err = Parse([]byte("[serve]\nrate_burts = 4\n"))
	if err == nil || !strings.Contains(err.Error(), "rate_burts") {
		t.Fatalf("unknown [serve] key must be rejected: %v", err)
	}
	_, err = Parse([]byte("[monitor]\nlistne = \"127.0.0.1:9123\"\n"))
	if err == nil || !strings.Contains(err.Error(), "listne") {
		t.Fatalf("unknown [monitor] key must be rejected: %v", err)
	}
	_, err = Parse([]byte("[stats]\ndri = \"/tmp\"\n"))
	if err == nil || !strings.Contains(err.Error(), "dri") {
		t.Fatalf("unknown [stats] key must be rejected: %v", err)
	}
}

func TestParseSyntaxError(t *testing.T) {
	_, err := Parse([]byte("[daemon\nlog_level = \"info\"\n"))
	if err == nil {
		t.Fatal("expected syntax error")
	}
	if !strings.Contains(err.Error(), "line 1") {
		t.Fatalf("error does not carry a line number: %v", err)
	}
}

func TestServerDefaults(t *testing.T) {
	cfg, err := Parse([]byte("[[server]]\naddress = \"time.invalid\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	s := cfg.Servers[0]
	if s.Name != "time.invalid" {
		t.Fatalf("name should default to address, got %q", s.Name)
	}
	if s.PollMin != DefaultPollMin || s.PollMax != DefaultPollMax {
		t.Fatalf("poll defaults: %d..%d", s.PollMin, s.PollMax)
	}
	if s.Key != 0 || s.Prefer || s.IBurst || s.NoSelect {
		t.Fatalf("flags should default off: %+v", s)
	}
	if cfg.Serve.Enabled() || cfg.Serve.RateLimitPPS != 8 || cfg.Serve.RateBurst != 16 || !cfg.Serve.KoD {
		t.Fatalf("serve defaults: %+v", cfg.Serve)
	}
	if cfg.Monitor.Enabled() || len(cfg.Monitor.Allow) != 2 {
		t.Fatalf("monitor defaults: %+v", cfg.Monitor)
	}
	if s.String() != "time.invalid" {
		t.Fatalf("String: %q", s.String())
	}
	s.Name = "home"
	if s.String() != "home (time.invalid)" {
		t.Fatalf("String with name: %q", s.String())
	}
}

// TestHostPort covers ParseServerAddress, the *only* parser for an upstream
// address (RF5X-022). The source package used to re-parse the same string
// with a second implementation, so a configuration -check accepted could
// still fail when the source was constructed, with the clock and the serial
// devices already open. The cases below are the union of both old tables.
func TestHostPort(t *testing.T) {
	cases := []struct {
		in   string
		host string
		port uint16
		ok   bool
	}{
		{"host", "host", 123, true},
		{"host:123", "host", 123, true},
		{"host:1234", "host", 1234, true},
		{"192.0.2.1", "192.0.2.1", 123, true},
		{"192.0.2.1:5000", "192.0.2.1", 5000, true},
		{"[2001:db8::1]", "2001:db8::1", 123, true},
		{"[2001:db8::1]:1234", "2001:db8::1", 1234, true},
		{"2001:db8::1", "2001:db8::1", 123, true},
		{"", "", 0, false},
		{":123", "", 0, false},
		{"host:", "", 0, false},
		{"host:0", "", 0, false},
		{"host:99999", "", 0, false},
		{"host:abc", "", 0, false},
		{"[2001:db8::1", "", 0, false},
		{"[2001:db8::1]x", "", 0, false},
		{"[nothost]", "", 0, false},
		{"a:b:c", "", 0, false},
		{"ho st", "", 0, false},
	}
	for _, c := range cases {
		s := Server{Address: c.in}
		host, port, err := s.HostPort()
		if c.ok {
			if err != nil {
				t.Errorf("%q: unexpected error %v", c.in, err)
				continue
			}
			if host != c.host || port != c.port {
				t.Errorf("%q: got %s:%d want %s:%d", c.in, host, port, c.host, c.port)
			}
		} else if err == nil {
			t.Errorf("%q: expected error, got %s:%d", c.in, host, port)
		}
	}
}

func validConfig() *Config {
	cfg := Default()
	cfg.Servers = []Server{
		{Name: "a", Address: "a.invalid", PollMin: 6, PollMax: 10},
		{Name: "b", Address: "b.invalid", PollMin: 6, PollMax: 10},
	}
	return cfg
}

func enableServe(c *Config) {
	c.Serve.Listen = []string{"127.0.0.1:123"}
	c.Serve.Allow = []string{"127.0.0.0/8"}
}

func TestValidateRules(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"no sources", func(c *Config) { c.Servers = nil }, "at least one [[server]] or [[refclock]]"},
		{"duplicate name", func(c *Config) { c.Servers[1].Name = "a" }, "duplicate name"},
		{"empty address", func(c *Config) { c.Servers[0].Address = "" }, "address must be set"},
		{"bad address", func(c *Config) { c.Servers[0].Address = "[::1" }, "missing ']'"},
		{"key too big", func(c *Config) { c.Servers[0].Key = 70000 }, "key 70000 out of range"},
		{"poll_min low", func(c *Config) { c.Servers[0].PollMin = 1 }, "poll_min 1 out of range"},
		{"poll_max high", func(c *Config) { c.Servers[0].PollMax = 20 }, "poll_max 20 out of range"},
		{"poll inverted", func(c *Config) { c.Servers[0].PollMin, c.Servers[0].PollMax = 8, 6 }, "poll_max 6 is less than poll_min 8"},
		{"two prefer", func(c *Config) { c.Servers[0].Prefer, c.Servers[1].Prefer = true, true }, "at most one source may be preferred"},
		{"prefer+noselect", func(c *Config) { c.Servers[0].Prefer, c.Servers[0].NoSelect = true, true }, "mutually exclusive"},
		{"key without keys file", func(c *Config) { c.Servers[0].Key = 1 }, "keys must be set"},
		{"serve no listen", func(c *Config) { c.Serve.Allow = []string{"127.0.0.0/8"} }, "listen must contain"},
		{"serve bad listen", func(c *Config) { enableServe(c); c.Serve.Listen[0] = "localhost:123" }, "numeric IP:port"},
		{"serve zero port", func(c *Config) { enableServe(c); c.Serve.Listen[0] = "127.0.0.1:0" }, "nonzero port"},
		{"serve duplicate listen", func(c *Config) { enableServe(c); c.Serve.Listen = append(c.Serve.Listen, c.Serve.Listen[0]) }, "duplicate listen"},
		{"serve bad allow", func(c *Config) { enableServe(c); c.Serve.Allow[0] = "127.0.0.1" }, "allow prefix"},
		{"serve bad deny", func(c *Config) { enableServe(c); c.Serve.Deny = []string{"bad"} }, "deny prefix"},
		{"serve duplicate allow", func(c *Config) { enableServe(c); c.Serve.Allow = []string{"127.0.0.0/8", "127.0.0.1/8"} }, "duplicate allow"},
		{"serve require disabled", func(c *Config) { c.Serve.RequireKey = map[string]uint32{"127.0.0.1/32": 1} }, "server is disabled"},
		{"serve bad require prefix", func(c *Config) { enableServe(c); c.Serve.RequireKey = map[string]uint32{"bad": 1} }, "require_key prefix"},
		{"serve bad require id", func(c *Config) { enableServe(c); c.Serve.RequireKey = map[string]uint32{"127.0.0.1/32": 0} }, "outside 1..65535"},
		{"serve key without keys file", func(c *Config) { enableServe(c); c.Serve.RequireKey = map[string]uint32{"127.0.0.1/32": 1} }, "keys must be set"},
		{"serve zero rate", func(c *Config) { enableServe(c); c.Serve.RateLimitPPS = 0 }, "rate_limit_pps"},
		{"serve low burst", func(c *Config) { enableServe(c); c.Serve.RateBurst = 0.5 }, "rate_burst"},
		{"serve tiny table", func(c *Config) { enableServe(c); c.Serve.MaxClients = 8 }, "max_clients 8 out of range"},
		{"serve huge table", func(c *Config) { enableServe(c); c.Serve.MaxClients = 1 << 30 }, "max_clients"},
		{"serve tiny buffer", func(c *Config) { enableServe(c); c.Serve.RecvBuffer = 4096 }, "recv_buffer 4096 must be 0"},
		{"serve huge buffer", func(c *Config) { enableServe(c); c.Serve.RecvBuffer = 1 << 30 }, "recv_buffer"},
		{"monitor bad listen", func(c *Config) { c.Monitor.Listen = "localhost:9123" }, "numeric IP:port"},
		{"monitor zero port", func(c *Config) { c.Monitor.Listen = "127.0.0.1:0" }, "nonzero port"},
		{"monitor empty allow", func(c *Config) { c.Monitor.Listen = "127.0.0.1:9123"; c.Monitor.Allow = nil }, "allow must contain"},
		{"monitor bad allow", func(c *Config) { c.Monitor.Listen = "127.0.0.1:9123"; c.Monitor.Allow = []string{"bad"} }, "allow prefix"},
		{"monitor duplicate allow", func(c *Config) {
			c.Monitor.Listen = "127.0.0.1:9123"
			c.Monitor.Allow = []string{"127.0.0.0/8", "127.0.0.1/8"}
		}, "duplicate allow"},
		{"monitor metadata disabled", func(c *Config) { c.Monitor.ID = "host" }, "listen must be set"},
		{"monitor bad id", func(c *Config) { c.Monitor.Listen = "127.0.0.1:9123"; c.Monitor.ID = "bad id" }, "monitor: id"},
		{"monitor bad name", func(c *Config) { c.Monitor.Listen = "127.0.0.1:9123"; c.Monitor.Name = " trailing " }, "monitor: name"},
		{"monitor bad role", func(c *Config) { c.Monitor.Listen = "127.0.0.1:9123"; c.Monitor.Roles = []string{"bad role"} }, "monitor: role"},
		{"monitor duplicate role", func(c *Config) { c.Monitor.Listen = "127.0.0.1:9123"; c.Monitor.Roles = []string{"pool", "pool"} }, "duplicate role"},
		{"stats current directory", func(c *Config) { c.Stats.Dir = "." }, "stats: dir"},
		{"bad log level", func(c *Config) { c.Daemon.LogLevel = "verbose" }, "log_level"},
		{"empty drift", func(c *Config) { c.Daemon.DriftFile = "" }, "drift_file must be set"},
		{"empty control", func(c *Config) { c.Daemon.Control = "" }, "control must be set"},
		{"min_survivors", func(c *Config) { c.Discipline.MinSurvivors = 0 }, "min_survivors"},
		{"holdover_max", func(c *Config) { c.Discipline.HoldoverMax = 0 }, "holdover_max"},
		{"max_slew high", func(c *Config) { c.Discipline.MaxSlewPPM = 501 }, "max_slew_ppm"},
		{"max_slew zero", func(c *Config) { c.Discipline.MaxSlewPPM = 0 }, "max_slew_ppm"},
		{"prefer_grace negative", func(c *Config) { c.Discipline.PreferGrace = -1 }, "prefer_grace"},
		{"prefer_grace too long", func(c *Config) { c.Discipline.PreferGrace = 3601 }, "prefer_grace"},
		{"step threshold", func(c *Config) { c.Step.Threshold = 0 }, "threshold"},
		{"step limit", func(c *Config) { c.Step.Limit = -2 }, "limit -2"},
		{"step panic", func(c *Config) { c.Step.Panic = 0.1 }, "panic 0.1 must be greater than threshold"},
		{"bad refclock type", func(c *Config) {
			c.Refclocks = []Refclock{{Name: "p", Type: "shm", Device: "/dev/null", LockJitter: 1e-6, PollMin: 4, PollMax: 7}}
		}, "not pps or gps"},
		{"bad refclock edge", func(c *Config) {
			c.Refclocks = []Refclock{{Name: "p", Type: "pps", Device: "/dev/null", Edge: "rising", LockJitter: 1e-6, PollMin: 4, PollMax: 7}}
		}, "not assert or clear"},
		{"bad refclock jitter", func(c *Config) {
			c.Refclocks = []Refclock{{Name: "p", Type: "pps", Device: "/dev/null", Edge: "assert", PollMin: 4, PollMax: 7}}
		}, "lock_jitter"},
		{"bad GPS baud", func(c *Config) {
			c.Refclocks = []Refclock{{Name: "g", Type: "gps", Device: "/dev/null", Baud: 123, PPS: "none", PPSEdge: "assert", Sentences: []string{"RMC"}, LockJitter: 1e-6, PollMin: 4, PollMax: 7}}
		}, "baud 123"},
		{"bad GPS PPS", func(c *Config) {
			c.Refclocks = []Refclock{{Name: "g", Type: "gps", Device: "/dev/null", Baud: 9600, PPS: "serial", PPSEdge: "assert", Sentences: []string{"RMC"}, LockJitter: 1e-6, PollMin: 4, PollMax: 7}}
		}, "absolute device path"},
		{"bad GPS sentence", func(c *Config) {
			c.Refclocks = []Refclock{{Name: "g", Type: "gps", Device: "/dev/null", Baud: 9600, PPS: "none", PPSEdge: "assert", Sentences: []string{"GGA"}, LockJitter: 1e-6, PollMin: 4, PollMax: 7}}
		}, "not RMC or ZDA"},
		{"duplicate source name", func(c *Config) {
			c.Refclocks = []Refclock{{Name: "a", Type: "pps", Device: "/dev/null", Edge: "assert", LockJitter: 1e-6, PollMin: 4, PollMax: 7}}
		}, "duplicate name"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := validConfig()
			if err := Validate(cfg); err != nil {
				t.Fatalf("baseline must validate: %v", err)
			}
			c.mutate(cfg)
			err := Validate(cfg)
			if err == nil {
				t.Fatalf("expected error containing %q", c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %q does not contain %q", err.Error(), c.want)
			}
		})
	}
}

func TestValidateReportsAll(t *testing.T) {
	cfg := validConfig()
	cfg.Servers[0].PollMin = 1
	cfg.Daemon.LogLevel = "loud"
	cfg.Step.Threshold = 0
	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected errors")
	}
	msg := err.Error()
	for _, want := range []string{"poll_min 1", "log_level", "threshold"} {
		if !strings.Contains(msg, want) {
			t.Errorf("joined error missing %q: %s", want, msg)
		}
	}
}

func TestStepLimitValues(t *testing.T) {
	for _, limit := range []int{-1, 0, 1, 3, 100} {
		cfg := validConfig()
		cfg.Step.Limit = limit
		if err := Validate(cfg); err != nil {
			t.Errorf("limit %d should be valid: %v", limit, err)
		}
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "carillon.toml")
	if err := os.WriteFile(path, []byte(coloExample), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Servers[0].Name != "home" {
		t.Fatalf("unexpected config: %+v", cfg.Servers[0])
	}
	if _, err := Load(filepath.Join(dir, "missing.toml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: %v", err)
	}
	bad := filepath.Join(dir, "bad.toml")
	if err := os.WriteFile(bad, []byte("[[server]]\naddress = \"x\"\npoll_min = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(bad); err == nil || !strings.Contains(err.Error(), "poll_min") {
		t.Fatalf("Load must validate: %v", err)
	}
}

func TestCheck(t *testing.T) {
	dir := t.TempDir()
	cfg := validConfig()
	cfg.Daemon.DriftFile = filepath.Join(dir, "state", "drift")
	cfg.Daemon.Control = filepath.Join(dir, "run", "carillon.sock")
	cfg.Daemon.Keys = filepath.Join(dir, "keys")
	cfg.Daemon.LeapFile = filepath.Join(dir, "leap-seconds.list")
	cfg.Stats.Dir = filepath.Join(dir, "stats")

	// Everything missing.
	err := Check(cfg)
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"drift_file", "control", "keys", "leapfile", "stats"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}

	if err := os.MkdirAll(filepath.Join(dir, "state"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.Stats.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.Daemon.Keys, []byte("1 AES128CMAC 00\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.Daemon.LeapFile, []byte("#\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Keys file too open.
	err = Check(cfg)
	if err == nil || !strings.Contains(err.Error(), "chmod 0600") {
		t.Fatalf("expected keys permission error, got %v", err)
	}
	if strings.Contains(err.Error(), "drift_file") || strings.Contains(err.Error(), "leapfile") {
		t.Fatalf("drift dir and leapfile should now pass: %v", err)
	}

	if err := os.Chmod(cfg.Daemon.Keys, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Check(cfg); err != nil {
		t.Fatalf("expected clean check, got %v", err)
	}

	// An existing drift file must be writable.
	if err := os.WriteFile(cfg.Daemon.DriftFile, []byte("0\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() != 0 {
		if err := Check(cfg); err == nil || !strings.Contains(err.Error(), "not writable") {
			t.Fatalf("expected drift_file not writable, got %v", err)
		}
	}
	if err := os.Chmod(cfg.Daemon.DriftFile, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Check(cfg); err != nil {
		t.Fatalf("writable drift file: %v", err)
	}

	// Drift file whose directory does not exist.
	cfg.Daemon.DriftFile = filepath.Join(dir, "nope", "drift")
	if err := Check(cfg); err == nil || !strings.Contains(err.Error(), "drift_file") {
		t.Fatalf("expected drift directory error, got %v", err)
	}
}

func TestDefaultPath(t *testing.T) {
	if p := DefaultPath(); !strings.HasSuffix(p, "/carillon/carillon.toml") {
		t.Fatalf("unexpected default path %q", p)
	}
}

func TestPublicAllowPrefixes(t *testing.T) {
	tests := []struct {
		name  string
		allow []string
		want  []string
	}{
		{"lan only", []string{"192.168.1.0/24", "10.0.0.0/8", "fd00:1::/64", "127.0.0.0/8", "::1/128"}, nil},
		{"default routes", []string{"0.0.0.0/0", "::/0"}, []string{"0.0.0.0/0", "::/0"}},
		{"global unicast v6", []string{"2000::/3"}, []string{"2000::/3"}},
		{"supernet of a private range", []string{"192.0.0.0/8"}, []string{"192.0.0.0/8"}},
		{"link local only", []string{"169.254.0.0/16", "fe80::/10"}, nil},
		// A routable delegation is not the internet: its occupants are hosts
		// the operator knows, and warning about it would be crying wolf.
		{"delegated v6 site", []string{"2603:8000:ae00:d304::/64"}, nil},
		{"routable v4 site", []string{"203.0.113.0/24"}, nil},
		{"the real deployments", []string{"172.19.0.0/16", "2000::/3"}, []string{"2000::/3"}},
		{"broader than any site", []string{"198.51.0.0/15", "2600::/12"}, []string{"198.51.0.0/15", "2600::/12"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Serve: Serve{Allow: tc.allow}}
			got := cfg.PublicAllowPrefixes()
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("public prefixes %v, want %v", got, tc.want)
			}
		})
	}
}

func TestServeTableAndBufferDefaults(t *testing.T) {
	cfg, err := Parse([]byte(coloExample))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Serve.MaxClients != 262144 || cfg.Serve.RecvBuffer != 4194304 {
		t.Fatalf("serve %+v", cfg.Serve)
	}
	// An omitted [serve] table keeps the built-in bound and the kernel's
	// own receive buffer.
	bare, err := Parse([]byte("[[server]]\naddress = \"192.0.2.1\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if bare.Serve.MaxClients != DefaultMaxClients || bare.Serve.RecvBuffer != 0 {
		t.Fatalf("defaults %+v", bare.Serve)
	}
}

// TestGPSWithSeparatePPSDeviceValidates covers RF5X-021(b): a GPS receiver on
// one tty with the pulse on a second callout tty is what main.go supports and
// what the Linux platform check accepts. It must validate everywhere; the
// FreeBSD check then reads that device's pps_mode sysctl rather than the
// receiver's.
func TestGPSWithSeparatePPSDeviceValidates(t *testing.T) {
	cfg := validConfig()
	cfg.Leap.Acquire = "nist"
	cfg.Refclocks = []Refclock{{
		Name: "gps", Type: "gps", Device: "/dev/cuaU0", Baud: 9600,
		PPS: "/dev/cuau1", PPSEdge: "assert", Sentences: []string{"RMC", "ZDA"},
		LockJitter: 1e-6, PollMin: 4, PollMax: 7,
	}}
	if err := Validate(cfg); err != nil {
		t.Fatalf("a separate PPS tty must validate: %v", err)
	}
}

// TestRefclockKeysAreRejectedByPresence covers RF5X-021(a) and RA6X-036.
// GPS-only keys on a bare PPS refclock — and the reverse — are accepted and
// silently ignored unless validation tests whether the operator *wrote* the
// key, because an explicit zero is indistinguishable from absence by value.
// The rule therefore only applies to parsed configuration; a Config built in
// Go cannot observe presence and its zero values are legitimate defaults.
func TestRefclockKeysAreRejectedByPresence(t *testing.T) {
	const preamble = "[leap]\nacquire = \"nist\"\n[[server]]\naddress = \"192.0.2.1\"\n\n[serve]\nlisten = [\"127.0.0.1:123\"]\nallow = [\"127.0.0.0/8\"]\n\n"
	check := func(t *testing.T, block, want string) {
		t.Helper()
		cfg, err := Parse([]byte(preamble + block))
		if err == nil {
			err = Validate(cfg)
		}
		if err == nil {
			t.Fatalf("silently accepted:\n%s", block)
		}
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not contain %q", err.Error(), want)
		}
	}

	pps := "[[refclock]]\ntype = \"pps\"\ndevice = \"/dev/pps0\"\n"
	for _, c := range []struct{ key, value, want string }{
		{"receiver", `"ublox"`, "receiver applies only to type gps"},
		{"default_baud", "9600", "default_baud applies only to type gps"},
		{"baud", "9600", "baud applies only to type gps"},
		{"baud", "0", "baud applies only to type gps"},
		{"pps", `"dcd"`, "pps applies only to type gps"},
		{"pps", `""`, "pps applies only to type gps"},
		{"pps_edge", `"clear"`, "pps_edge applies only to type gps"},
		{"pps_edge", `""`, "pps_edge applies only to type gps"},
		{"pps_offset", "0.001", "pps_offset applies only to type gps"},
		{"pps_offset", "0.0", "pps_offset applies only to type gps"},
		{"nmea_offset", "0.15", "nmea_offset applies only to type gps"},
		{"nmea_offset", "0.0", "nmea_offset applies only to type gps"},
		{"sentences", `["RMC"]`, "sentences applies only to type gps"},
		{"sentences", "[]", "sentences applies only to type gps"},
	} {
		t.Run("pps/"+c.key+"="+c.value, func(t *testing.T) {
			check(t, pps+c.key+" = "+c.value+"\n", c.want)
		})
	}

	gps := "[[refclock]]\ntype = \"gps\"\ndevice = \"/dev/ttyS0\"\n"
	for _, c := range []struct{ key, value, want string }{
		{"edge", `"assert"`, "edge applies only to type pps"},
		{"edge", `""`, "edge applies only to type pps"},
		{"offset", "0.001", "offset applies only to type pps"},
		{"offset", "0.0", "offset applies only to type pps"},
	} {
		t.Run("gps/"+c.key+"="+c.value, func(t *testing.T) {
			check(t, gps+c.key+" = "+c.value+"\n", c.want)
		})
	}

	t.Run("pps keys with pps = none", func(t *testing.T) {
		check(t, gps+"pps = \"none\"\npps_offset = 0.0\n",
			"pps_offset applies only when pps is enabled")
	})

	for _, c := range []struct {
		name, settings, want string
	}{
		{"receiver without default", "receiver = \"ublox\"\n", "receiver requires default_baud"},
		{"default without receiver", "default_baud = 9600\n", "default_baud requires receiver"},
		{"unsupported receiver", "receiver = \"other\"\ndefault_baud = 9600\n", "receiver \"other\" is not supported"},
		{"equal rates", "receiver = \"ublox\"\ndefault_baud = 9600\nbaud = 9600\n", "default_baud and baud must differ"},
		{"zero default", "receiver = \"ublox\"\ndefault_baud = 0\n", "default_baud 0 is not one of"},
	} {
		t.Run("gps/"+c.name, func(t *testing.T) {
			check(t, gps+c.settings, c.want)
		})
	}

	t.Run("valid blocks still parse", func(t *testing.T) {
		for _, block := range []string{
			pps,
			pps + "edge = \"clear\"\noffset = 0.000001\n",
			gps,
			gps + "pps = \"none\"\nnmea_offset = 0.15\n",
			gps + "pps = \"dcd\"\npps_edge = \"assert\"\npps_offset = 0.0\nnmea_offset = 0.15\nbaud = 9600\nsentences = [\"RMC\"]\n",
			gps + "receiver = \"ublox\"\ndefault_baud = 9600\nbaud = 38400\n",
		} {
			cfg, err := Parse([]byte(preamble + block))
			if err != nil {
				t.Fatalf("parse:\n%s\n%v", block, err)
			}
			if err := Validate(cfg); err != nil {
				t.Fatalf("validate:\n%s\n%v", block, err)
			}
		}
	})

	t.Run("a Config built in Go is unaffected", func(t *testing.T) {
		cfg := validConfig()
		cfg.Leap.Acquire = "nist"
		cfg.Refclocks = []Refclock{{
			Name: "p", Type: "pps", Device: "/dev/null", Edge: "assert",
			LockJitter: 1e-6, PollMin: 4, PollMax: 7,
		}}
		if err := Validate(cfg); err != nil {
			t.Fatalf("a programmatic PPS refclock with zero-valued GPS fields was refused: %v", err)
		}
	})
}
