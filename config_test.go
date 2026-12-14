package main

import (
	"reflect"
	"strconv"
	"strings"
	"testing"

	"hostrecord/models"
)

// envFunc turns a map into a getenv function.
func envFunc(env map[string]string) func(string) string {
	return func(k string) string { return env[k] }
}

// baseEnv returns a minimal valid environment, with overrides applied.
// An override of "\x00" removes the variable.
func baseEnv(overrides map[string]string) map[string]string {
	env := map[string]string{
		"HOSTRECORD_IF":       "eth2",
		"HOSTRECORD_DNS_ZONE": "Z123",
		"HOSTRECORD_DNS_NAME": "router.example.com",
	}
	for k, v := range overrides {
		if v == "\x00" {
			delete(env, k)
		} else {
			env[k] = v
		}
	}
	return env
}

// TestLoadConfigDefaults checks the minimal environment and its defaults.
func TestLoadConfigDefaults(t *testing.T) {
	cfg, err := loadConfig(envFunc(baseEnv(nil)))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := &Config{
		Interface: "eth2",
		Stack:     StackDual,
		DNSZone:   "Z123",
		DNSName:   "router.example.com",
		DNSTTL:    60,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("got %+v, want %+v", cfg, want)
	}
}

// TestLoadConfigFull checks that every variable is read.
func TestLoadConfigFull(t *testing.T) {
	cfg, err := loadConfig(envFunc(baseEnv(map[string]string{
		"HOSTRECORD_STACK":      "2",
		"HOSTRECORD_DNS_TTL":    "300",
		"HOSTRECORD_AWS_KEY":    "AKIAEXAMPLE",
		"HOSTRECORD_AWS_SECRET": "s3cret",
	})))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := &Config{
		Interface: "eth2",
		Stack:     StackIPv6,
		DNSZone:   "Z123",
		DNSName:   "router.example.com",
		DNSTTL:    300,
		AWSKey:    "AKIAEXAMPLE",
		AWSSecret: "s3cret",
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("got %+v, want %+v", cfg, want)
	}
}

// TestLoadConfigIPv6Temporary checks the default (off) and the accepted spellings.
func TestLoadConfigIPv6Temporary(t *testing.T) {
	for v, want := range map[string]bool{
		"": false, "0": false, "false": false, "no": false, "off": false, "FALSE": false,
		"1": true, "true": true, "yes": true, "on": true, " On ": true,
	} {
		cfg, err := loadConfig(envFunc(baseEnv(map[string]string{"HOSTRECORD_IPV6_TEMPORARY": v})))
		if err != nil {
			t.Errorf("%q: unexpected error: %v", v, err)
			continue
		}
		if cfg.IPv6Temporary != want {
			t.Errorf("%q: IPv6Temporary = %v, want %v", v, cfg.IPv6Temporary, want)
		}
	}
}

// TestLoadConfigErrors is table-driven: each case breaks one variable and
// expects an error naming it (and, where useful, a hint about the problem).
func TestLoadConfigErrors(t *testing.T) {
	tests := []struct {
		name      string
		overrides map[string]string
		wantVar   string
		wantText  string
	}{
		{"missing interface", map[string]string{"HOSTRECORD_IF": "\x00"}, "HOSTRECORD_IF", "required"},
		{"empty interface", map[string]string{"HOSTRECORD_IF": ""}, "HOSTRECORD_IF", "required"},
		{"blank interface", map[string]string{"HOSTRECORD_IF": "  \t"}, "HOSTRECORD_IF", "required"},
		{"missing zone", map[string]string{"HOSTRECORD_DNS_ZONE": "\x00"}, "HOSTRECORD_DNS_ZONE", "required"},
		{"empty zone", map[string]string{"HOSTRECORD_DNS_ZONE": ""}, "HOSTRECORD_DNS_ZONE", "required"},
		{"zone prefix only", map[string]string{"HOSTRECORD_DNS_ZONE": "/hostedzone/"}, "HOSTRECORD_DNS_ZONE", "empty"},
		{"missing name", map[string]string{"HOSTRECORD_DNS_NAME": "\x00"}, "HOSTRECORD_DNS_NAME", "required"},
		{"empty name", map[string]string{"HOSTRECORD_DNS_NAME": ""}, "HOSTRECORD_DNS_NAME", "required"},
		{"name with space", map[string]string{"HOSTRECORD_DNS_NAME": "a b.example.com"}, "HOSTRECORD_DNS_NAME", "whitespace"},
		{"stack non-numeric", map[string]string{"HOSTRECORD_STACK": "dual"}, "HOSTRECORD_STACK", "not an integer"},
		{"stack float", map[string]string{"HOSTRECORD_STACK": "1.5"}, "HOSTRECORD_STACK", "not an integer"},
		{"stack negative", map[string]string{"HOSTRECORD_STACK": "-1"}, "HOSTRECORD_STACK", "out of range"},
		{"stack too big", map[string]string{"HOSTRECORD_STACK": "3"}, "HOSTRECORD_STACK", "out of range"},
		{"ttl non-numeric", map[string]string{"HOSTRECORD_DNS_TTL": "soon"}, "HOSTRECORD_DNS_TTL", "not an integer"},
		{"ttl zero", map[string]string{"HOSTRECORD_DNS_TTL": "0"}, "HOSTRECORD_DNS_TTL", "out of range"},
		{"ttl negative", map[string]string{"HOSTRECORD_DNS_TTL": "-5"}, "HOSTRECORD_DNS_TTL", "out of range"},
		{"ttl above route53 max", map[string]string{"HOSTRECORD_DNS_TTL": "2147483648"}, "HOSTRECORD_DNS_TTL", "out of range"},
		{"ttl overflows int64", map[string]string{"HOSTRECORD_DNS_TTL": "99999999999999999999"}, "HOSTRECORD_DNS_TTL", "out of range"},
		{"key without secret", map[string]string{"HOSTRECORD_AWS_KEY": "AKIA"}, "HOSTRECORD_AWS_SECRET", "AWS_KEY"},
		{"key with empty secret", map[string]string{"HOSTRECORD_AWS_KEY": "AKIA", "HOSTRECORD_AWS_SECRET": " "}, "HOSTRECORD_AWS_SECRET", "AWS_KEY"},
		{"temporary not a boolean", map[string]string{"HOSTRECORD_IPV6_TEMPORARY": "maybe"}, "HOSTRECORD_IPV6_TEMPORARY", "not a boolean"},
		{"temporary number", map[string]string{"HOSTRECORD_IPV6_TEMPORARY": "2"}, "HOSTRECORD_IPV6_TEMPORARY", "not a boolean"},
		{"secret without key", map[string]string{"HOSTRECORD_AWS_SECRET": "s3cret"}, "HOSTRECORD_AWS_KEY", "AWS_SECRET"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := loadConfig(envFunc(baseEnv(tt.overrides)))
			if err == nil {
				t.Fatalf("expected error, got config %+v", cfg)
			}
			if cfg != nil {
				t.Errorf("config must be nil on error, got %+v", cfg)
			}
			if !strings.HasPrefix(err.Error(), tt.wantVar+":") {
				t.Errorf("error %q does not start with %q", err, tt.wantVar+":")
			}
			if !strings.Contains(err.Error(), tt.wantText) {
				t.Errorf("error %q does not contain %q", err, tt.wantText)
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("error leaks the secret: %q", err)
			}
		})
	}
}

// TestLoadConfigNormalization covers trimming and the name/zone rules.
func TestLoadConfigNormalization(t *testing.T) {
	tests := []struct {
		name      string
		overrides map[string]string
		check     func(*Config) (got, want string)
	}{
		{"name lowercased and trimmed", map[string]string{"HOSTRECORD_DNS_NAME": "  Router.Example.COM \n"},
			func(c *Config) (string, string) { return c.DNSName, "router.example.com" }},
		{"trailing dot kept", map[string]string{"HOSTRECORD_DNS_NAME": "router.example.com."},
			func(c *Config) (string, string) { return c.DNSName, "router.example.com." }},
		{"zone prefix stripped", map[string]string{"HOSTRECORD_DNS_ZONE": "/hostedzone/Z999"},
			func(c *Config) (string, string) { return c.DNSZone, "Z999" }},
		{"interface trimmed", map[string]string{"HOSTRECORD_IF": " ppp0 "},
			func(c *Config) (string, string) { return c.Interface, "ppp0" }},
		{"empty ttl uses default", map[string]string{"HOSTRECORD_DNS_TTL": ""},
			func(c *Config) (string, string) { return itoa(c.DNSTTL), "60" }},
		{"empty stack uses default", map[string]string{"HOSTRECORD_STACK": " "},
			func(c *Config) (string, string) { return itoa(int64(c.Stack)), "0" }},
		{"ttl with spaces", map[string]string{"HOSTRECORD_DNS_TTL": " 120 "},
			func(c *Config) (string, string) { return itoa(c.DNSTTL), "120" }},
		{"empty aws pair is fine", map[string]string{"HOSTRECORD_AWS_KEY": "", "HOSTRECORD_AWS_SECRET": ""},
			func(c *Config) (string, string) { return c.AWSKey + c.AWSSecret, "" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := loadConfig(envFunc(baseEnv(tt.overrides)))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got, want := tt.check(cfg); got != want {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// TestLoadConfigFromEnv checks that LoadConfig reads the real environment.
func TestLoadConfigFromEnv(t *testing.T) {
	t.Setenv("HOSTRECORD_IF", "wan")
	t.Setenv("HOSTRECORD_DNS_ZONE", "Z1")
	t.Setenv("HOSTRECORD_DNS_NAME", "h.example.com")
	t.Setenv("HOSTRECORD_STACK", "")
	t.Setenv("HOSTRECORD_DNS_TTL", "")
	t.Setenv("HOSTRECORD_AWS_KEY", "")
	t.Setenv("HOSTRECORD_AWS_SECRET", "")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Interface != "wan" || cfg.DNSTTL != 60 || cfg.Stack != StackDual {
		t.Errorf("unexpected config %+v", cfg)
	}
}

// TestWantsFamily maps each stack mode to the record types it publishes.
func TestWantsFamily(t *testing.T) {
	tests := []struct {
		stack Stack
		typ   models.RecordType
		want  bool
	}{
		{StackDual, models.TypeA, true},
		{StackDual, models.TypeAAAA, true},
		{StackIPv4, models.TypeA, true},
		{StackIPv4, models.TypeAAAA, false},
		{StackIPv6, models.TypeA, false},
		{StackIPv6, models.TypeAAAA, true},
		{StackDual, "TXT", false},
	}
	for _, tt := range tests {
		c := &Config{Stack: tt.stack}
		if got := c.WantsFamily(tt.typ); got != tt.want {
			t.Errorf("stack %d type %s: got %v, want %v", tt.stack, tt.typ, got, tt.want)
		}
	}
}
