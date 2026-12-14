package models

// RecordType is a DNS record type managed by hostrecord.
type RecordType string

const (
	// TypeA is an IPv4 address record.
	TypeA RecordType = "A"
	// TypeAAAA is an IPv6 address record.
	TypeAAAA RecordType = "AAAA"
)

// Record is a single address of one family, e.g. {A, "192.0.2.10"}.
// It is comparable and usable as a map key.
type Record struct {
	Type RecordType
	IP   string
}
