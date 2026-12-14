package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/aws/aws-sdk-go-v2/service/route53/types"
	"github.com/aws/smithy-go"

	"hostrecord/models"
)

// DNS publishes the desired address set of one record type.
type DNS interface {
	// Sync makes the record set (configured name, given type) equal to ips.
	// ips is the complete, sorted, de-duplicated desired value list.
	// An empty ips means the record set must not exist: delete it (using the
	// live values/TTL from Route 53), and succeed if it is already absent.
	Sync(ctx context.Context, t models.RecordType, ips []string) error
}

const (
	// route53Region is the signing region. Route 53 is a global service.
	route53Region = "us-east-1"
	// route53CallTimeout bounds every single API call.
	route53CallTimeout = 30 * time.Second
	// errInvalidChangeBatch is the Route 53 error code for a rejected change batch.
	errInvalidChangeBatch = "InvalidChangeBatch"
)

// route53API is the subset of the Route 53 client used by Route53.
// *route53.Client satisfies it; tests inject a fake.
type route53API interface {
	ChangeResourceRecordSets(ctx context.Context, in *route53.ChangeResourceRecordSetsInput, optFns ...func(*route53.Options)) (*route53.ChangeResourceRecordSetsOutput, error)
	ListResourceRecordSets(ctx context.Context, in *route53.ListResourceRecordSetsInput, optFns ...func(*route53.Options)) (*route53.ListResourceRecordSetsOutput, error)
}

// Route53 is the DNS implementation backed by AWS Route 53.
type Route53 struct {
	api     route53API
	zone    string
	name    string
	ttl     int64
	timeout time.Duration
}

var _ DNS = (*Route53)(nil)

// NewRoute53 builds a Route53 client from cfg. Static credentials are used
// when cfg.AWSKey is set, otherwise the default AWS credential chain.
func NewRoute53(ctx context.Context, cfg *Config) (*Route53, error) {
	opts := []func(*config.LoadOptions) error{config.WithRegion(route53Region)}
	if cfg.AWSKey != "" {
		opts = append(opts, config.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(cfg.AWSKey, cfg.AWSSecret, "")))
	}
	awsCfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}
	return NewRoute53WithAPI(route53.NewFromConfig(awsCfg), cfg), nil
}

// NewRoute53WithAPI builds a Route53 on top of an existing API client. It is
// the injection point for tests.
func NewRoute53WithAPI(api route53API, cfg *Config) *Route53 {
	return &Route53{
		api:     api,
		zone:    cfg.DNSZone,
		name:    cfg.DNSName,
		ttl:     cfg.DNSTTL,
		timeout: route53CallTimeout,
	}
}

// Sync makes the record set (r.name, t) equal to ips. A non-empty ips is
// written with one UPSERT holding every value. An empty ips deletes the live
// record set, or does nothing when it does not exist.
func (r *Route53) Sync(ctx context.Context, t models.RecordType, ips []string) error {
	if t != models.TypeA && t != models.TypeAAAA {
		return fmt.Errorf("route53 sync: unsupported record type %q", t)
	}
	ips = normalizeIPs(ips)
	if len(ips) == 0 {
		return r.delete(ctx, t)
	}
	return r.upsert(ctx, t, ips)
}

// normalizeIPs returns a sorted, de-duplicated copy of ips without empty entries.
func normalizeIPs(ips []string) []string {
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		if ip != "" {
			out = append(out, ip)
		}
	}
	sort.Strings(out)
	n := 0
	for i, ip := range out {
		if i == 0 || ip != out[n-1] {
			out[n] = ip
			n++
		}
	}
	return out[:n]
}

// upsert writes the complete value list as one record set.
func (r *Route53) upsert(ctx context.Context, t models.RecordType, ips []string) error {
	rrs := make([]types.ResourceRecord, len(ips))
	for i, ip := range ips {
		rrs[i] = types.ResourceRecord{Value: aws.String(ip)}
	}
	rrset := &types.ResourceRecordSet{
		Name:            aws.String(r.name),
		Type:            types.RRType(t),
		TTL:             aws.Int64(r.ttl),
		ResourceRecords: rrs,
	}
	if err := r.change(ctx, types.ChangeActionUpsert, rrset); err != nil {
		return err
	}
	log.Printf("hostrecord: route53 UPSERT %s %s", t, strings.Join(ips, ","))
	return nil
}

// delete removes the live record set. Route 53 only accepts a DELETE that
// matches the live TTL and values exactly, so the record set is listed first
// and sent back unchanged. A missing record set is success. If the DELETE is
// rejected with InvalidChangeBatch (the record changed in between) it is
// listed again and retried once.
func (r *Route53) delete(ctx context.Context, t models.RecordType) error {
	live, err := r.live(ctx, t)
	if err != nil || live == nil {
		return err
	}
	err = r.change(ctx, types.ChangeActionDelete, live)
	if err != nil && errorCode(err) == errInvalidChangeBatch {
		live, lerr := r.live(ctx, t)
		if lerr != nil {
			return lerr
		}
		if live == nil {
			return nil // removed by someone else in the meantime
		}
		err = r.change(ctx, types.ChangeActionDelete, live)
	}
	if err != nil {
		return err
	}
	log.Printf("hostrecord: route53 DELETE %s %s", t, liveValues(live))
	return nil
}

// live returns the existing record set for (r.name, t), or nil when absent.
func (r *Route53) live(ctx context.Context, t models.RecordType) (*types.ResourceRecordSet, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	out, err := r.api.ListResourceRecordSets(ctx, &route53.ListResourceRecordSetsInput{
		HostedZoneId:    aws.String(r.zone),
		StartRecordName: aws.String(r.name),
		StartRecordType: types.RRType(t),
		MaxItems:        aws.Int32(1),
	})
	if err != nil {
		return nil, fmt.Errorf("route53 list %s %s: %s: %w", r.name, t, errorCode(err), err)
	}
	for i := range out.ResourceRecordSets {
		rs := &out.ResourceRecordSets[i]
		if rs.Type == types.RRType(t) && sameName(aws.ToString(rs.Name), r.name) {
			return rs, nil
		}
	}
	return nil, nil
}

// change sends a single-change batch.
func (r *Route53) change(ctx context.Context, action types.ChangeAction, rrset *types.ResourceRecordSet) error {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	_, err := r.api.ChangeResourceRecordSets(ctx, &route53.ChangeResourceRecordSetsInput{
		HostedZoneId: aws.String(r.zone),
		ChangeBatch: &types.ChangeBatch{
			Changes: []types.Change{{Action: action, ResourceRecordSet: rrset}},
		},
	})
	if err != nil {
		return fmt.Errorf("route53 %s %s %s: %s: %w",
			strings.ToLower(string(action)), rrset.Type, aws.ToString(rrset.Name), errorCode(err), err)
	}
	return nil
}

// liveValues renders the values of a record set for logging.
func liveValues(rs *types.ResourceRecordSet) string {
	vals := make([]string, 0, len(rs.ResourceRecords))
	for _, rr := range rs.ResourceRecords {
		vals = append(vals, aws.ToString(rr.Value))
	}
	if rs.AliasTarget != nil {
		vals = append(vals, "alias:"+aws.ToString(rs.AliasTarget.DNSName))
	}
	return strings.Join(vals, ",")
}

// errorCode returns the AWS API error code of err, or "unknown".
func errorCode(err error) string {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode()
	}
	return "unknown"
}

// sameName compares two DNS names the way Route 53 does: case-insensitive,
// ignoring a trailing dot and decoding \ooo octal escapes (for example
// `\052` for `*`).
func sameName(a, b string) bool {
	return canonicalName(a) == canonicalName(b)
}

// canonicalName lowercases name, strips the trailing dot and decodes \ooo escapes.
func canonicalName(name string) string {
	var sb strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c == '\\' && i+4 <= len(name) {
			if v, err := strconv.ParseUint(name[i+1:i+4], 8, 8); err == nil {
				c = byte(v)
				i += 3
			}
		}
		sb.WriteByte(c)
	}
	return strings.TrimSuffix(strings.ToLower(sb.String()), ".")
}
