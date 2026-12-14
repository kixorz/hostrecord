package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode"

	"hostrecord/models"
)

// Stack selects which address families are published.
type Stack int

const (
	StackDual Stack = 0 // A and AAAA
	StackIPv4 Stack = 1 // A only
	StackIPv6 Stack = 2 // AAAA only
)

// Config is the runtime configuration, loaded from HOSTRECORD_* env vars.
type Config struct {
	Interface string // HOSTRECORD_IF
	Stack     Stack  // HOSTRECORD_STACK, default 0
	DNSZone   string // HOSTRECORD_DNS_ZONE
	DNSName   string // HOSTRECORD_DNS_NAME
	DNSTTL    int64  // HOSTRECORD_DNS_TTL, default 60, > 0
	AWSKey    string // HOSTRECORD_AWS_KEY, optional (default credential chain if empty)
	AWSSecret string // HOSTRECORD_AWS_SECRET, required if AWSKey is set

	// IPv6Temporary publishes IPv6 temporary (privacy, RFC 4941) addresses
	// too. HOSTRECORD_IPV6_TEMPORARY, default false: they rotate every few
	// hours or days and are meant for outgoing connections only.
	IPv6Temporary bool
}

// maxTTL is the largest TTL Route 53 accepts (2^31-1 seconds).
const maxTTL = 2147483647

// defaultTTL is used when HOSTRECORD_DNS_TTL is unset or empty.
const defaultTTL = 60

// WantsFamily reports whether records of type t are published under the
// configured Stack. Unknown types are never wanted.
func (c *Config) WantsFamily(t models.RecordType) bool {
	switch t {
	case models.TypeA:
		return c.Stack == StackDual || c.Stack == StackIPv4
	case models.TypeAAAA:
		return c.Stack == StackDual || c.Stack == StackIPv6
	}
	return false
}

// LoadConfig reads the configuration from the process environment.
// See loadConfig for the rules.
func LoadConfig() (*Config, error) {
	return loadConfig(os.Getenv)
}

// loadConfig builds a Config from getenv (os.Getenv in production, a map
// lookup in tests). It returns the first problem found as an error that
// names the offending variable; secret values are never included.
//
// Rules:
//   - Every value is trimmed of surrounding whitespace. An empty value counts
//     as unset, so init scripts may export empty variables for unset UCI
//     options.
//   - HOSTRECORD_IF, HOSTRECORD_DNS_ZONE and HOSTRECORD_DNS_NAME are required.
//   - HOSTRECORD_STACK defaults to 0 and must be 0, 1 or 2.
//   - HOSTRECORD_DNS_TTL defaults to 60 and must be an integer in 1..2147483647.
//   - HOSTRECORD_IPV6_TEMPORARY defaults to false; accepts 0/1, true/false,
//     yes/no and on/off (UCI booleans).
//   - HOSTRECORD_AWS_KEY and HOSTRECORD_AWS_SECRET are optional, but setting
//     one requires the other.
//
// Normalization: DNSName is lowercased (DNS names are case-insensitive and
// Route 53 stores them lowercase) and may not contain whitespace; a trailing
// dot is kept as given, neither added nor removed. DNSZone has a leading
// "/hostedzone/" removed so the ID copied from API output works too.
func loadConfig(getenv func(string) string) (*Config, error) {
	get := func(name string) string { return strings.TrimSpace(getenv(name)) }
	required := func(name string) (string, error) {
		v := get(name)
		if v == "" {
			return "", fmt.Errorf("%s: required but not set or empty", name)
		}
		return v, nil
	}

	cfg := &Config{Stack: StackDual, DNSTTL: defaultTTL}
	var err error

	if cfg.Interface, err = required("HOSTRECORD_IF"); err != nil {
		return nil, err
	}

	if v := get("HOSTRECORD_STACK"); v != "" {
		n, perr := strconv.Atoi(v)
		if perr != nil {
			return nil, fmt.Errorf("HOSTRECORD_STACK: %q is not an integer (want 0, 1 or 2)", v)
		}
		if n < int(StackDual) || n > int(StackIPv6) {
			return nil, fmt.Errorf("HOSTRECORD_STACK: %d out of range (0 dual, 1 IPv4, 2 IPv6)", n)
		}
		cfg.Stack = Stack(n)
	}

	zone, err := required("HOSTRECORD_DNS_ZONE")
	if err != nil {
		return nil, err
	}
	cfg.DNSZone = strings.TrimPrefix(zone, "/hostedzone/")
	if cfg.DNSZone == "" {
		return nil, errors.New("HOSTRECORD_DNS_ZONE: empty hosted zone ID")
	}

	name, err := required("HOSTRECORD_DNS_NAME")
	if err != nil {
		return nil, err
	}
	if strings.ContainsFunc(name, unicode.IsSpace) {
		return nil, fmt.Errorf("HOSTRECORD_DNS_NAME: %q contains whitespace", name)
	}
	cfg.DNSName = strings.ToLower(name)

	if v := get("HOSTRECORD_DNS_TTL"); v != "" {
		n, perr := strconv.ParseInt(v, 10, 64)
		if perr != nil {
			var ne *strconv.NumError
			if errors.As(perr, &ne) && ne.Err == strconv.ErrRange {
				return nil, fmt.Errorf("HOSTRECORD_DNS_TTL: %q out of range (1..%d)", v, maxTTL)
			}
			return nil, fmt.Errorf("HOSTRECORD_DNS_TTL: %q is not an integer", v)
		}
		if n < 1 || n > maxTTL {
			return nil, fmt.Errorf("HOSTRECORD_DNS_TTL: %d out of range (1..%d)", n, maxTTL)
		}
		cfg.DNSTTL = n
	}

	if v := get("HOSTRECORD_IPV6_TEMPORARY"); v != "" {
		b, perr := parseBool(v)
		if perr != nil {
			return nil, fmt.Errorf("HOSTRECORD_IPV6_TEMPORARY: %q is not a boolean (want 0 or 1)", v)
		}
		cfg.IPv6Temporary = b
	}

	cfg.AWSKey = get("HOSTRECORD_AWS_KEY")
	cfg.AWSSecret = get("HOSTRECORD_AWS_SECRET")
	if cfg.AWSKey != "" && cfg.AWSSecret == "" {
		return nil, errors.New("HOSTRECORD_AWS_SECRET: required when HOSTRECORD_AWS_KEY is set")
	}
	if cfg.AWSSecret != "" && cfg.AWSKey == "" {
		return nil, errors.New("HOSTRECORD_AWS_KEY: required when HOSTRECORD_AWS_SECRET is set")
	}

	return cfg, nil
}

// parseBool accepts the spellings UCI uses for booleans.
func parseBool(v string) (bool, error) {
	switch strings.ToLower(v) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, errors.New("not a boolean")
}
