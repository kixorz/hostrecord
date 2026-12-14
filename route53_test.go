package main

import (
	"context"
	"encoding/csv"
	"errors"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/aws/aws-sdk-go-v2/service/route53/types"
	"github.com/aws/smithy-go"

	"hostrecord/models"
)

const (
	testZone = "Z123"
	testName = "home.example.com"
)

// fakeRoute53 captures requests and returns scripted responses.
type fakeRoute53 struct {
	lists   []*route53.ListResourceRecordSetsInput
	changes []*route53.ChangeResourceRecordSetsInput

	// listFn / changeFn receive the zero-based call number.
	listFn   func(ctx context.Context, n int) (*route53.ListResourceRecordSetsOutput, error)
	changeFn func(ctx context.Context, n int) error
}

func (f *fakeRoute53) ListResourceRecordSets(ctx context.Context, in *route53.ListResourceRecordSetsInput, _ ...func(*route53.Options)) (*route53.ListResourceRecordSetsOutput, error) {
	f.lists = append(f.lists, in)
	if f.listFn == nil {
		return &route53.ListResourceRecordSetsOutput{}, nil
	}
	return f.listFn(ctx, len(f.lists)-1)
}

func (f *fakeRoute53) ChangeResourceRecordSets(ctx context.Context, in *route53.ChangeResourceRecordSetsInput, _ ...func(*route53.Options)) (*route53.ChangeResourceRecordSetsOutput, error) {
	f.changes = append(f.changes, in)
	if f.changeFn != nil {
		if err := f.changeFn(ctx, len(f.changes)-1); err != nil {
			return nil, err
		}
	}
	return &route53.ChangeResourceRecordSetsOutput{}, nil
}

func newTestRoute53(api route53API) *Route53 {
	return NewRoute53WithAPI(api, &Config{DNSZone: testZone, DNSName: testName, DNSTTL: 60})
}

// liveSet builds a record set as returned by ListResourceRecordSets.
func liveSet(name string, t types.RRType, ttl int64, values ...string) *route53.ListResourceRecordSetsOutput {
	rrs := make([]types.ResourceRecord, len(values))
	for i, v := range values {
		rrs[i] = types.ResourceRecord{Value: aws.String(v)}
	}
	return &route53.ListResourceRecordSetsOutput{ResourceRecordSets: []types.ResourceRecordSet{{
		Name: aws.String(name), Type: t, TTL: aws.Int64(ttl), ResourceRecords: rrs,
	}}}
}

func apiError(code string) error {
	return &smithy.GenericAPIError{Code: code, Message: "boom"}
}

// onlyChange asserts a single change in the request and returns it.
func onlyChange(t *testing.T, in *route53.ChangeResourceRecordSetsInput) types.Change {
	t.Helper()
	if aws.ToString(in.HostedZoneId) != testZone {
		t.Errorf("zone = %q, want %q", aws.ToString(in.HostedZoneId), testZone)
	}
	if in.ChangeBatch == nil || len(in.ChangeBatch.Changes) != 1 {
		t.Fatalf("want exactly one change, got %+v", in.ChangeBatch)
	}
	return in.ChangeBatch.Changes[0]
}

func values(rs *types.ResourceRecordSet) []string {
	out := make([]string, len(rs.ResourceRecords))
	for i, rr := range rs.ResourceRecords {
		out[i] = aws.ToString(rr.Value)
	}
	return out
}

func TestSyncUpsert(t *testing.T) {
	tests := []struct {
		name string
		typ  models.RecordType
		ips  []string
		want []string
	}{
		{"single A", models.TypeA, []string{"192.0.2.10"}, []string{"192.0.2.10"}},
		{"single AAAA", models.TypeAAAA, []string{"2001:db8::1"}, []string{"2001:db8::1"}},
		{"multiple A in one record set", models.TypeA, []string{"192.0.2.10", "198.51.100.7"}, []string{"192.0.2.10", "198.51.100.7"}},
		{"unsorted values are sorted", models.TypeAAAA, []string{"2001:db8::2", "2001:db8::1"}, []string{"2001:db8::1", "2001:db8::2"}},
		{"duplicates removed", models.TypeA, []string{"192.0.2.10", "192.0.2.10", "192.0.2.9"}, []string{"192.0.2.10", "192.0.2.9"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			api := &fakeRoute53{}
			if err := newTestRoute53(api).Sync(context.Background(), tc.typ, tc.ips); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			if len(api.lists) != 0 {
				t.Errorf("upsert must not list, got %d list calls", len(api.lists))
			}
			if len(api.changes) != 1 {
				t.Fatalf("change calls = %d, want 1", len(api.changes))
			}
			ch := onlyChange(t, api.changes[0])
			if ch.Action != types.ChangeActionUpsert {
				t.Errorf("action = %s, want UPSERT", ch.Action)
			}
			rs := ch.ResourceRecordSet
			if string(rs.Type) != string(tc.typ) {
				t.Errorf("type = %s, want %s", rs.Type, tc.typ)
			}
			if aws.ToString(rs.Name) != testName {
				t.Errorf("name = %q, want %q", aws.ToString(rs.Name), testName)
			}
			if aws.ToInt64(rs.TTL) != 60 {
				t.Errorf("ttl = %d, want 60", aws.ToInt64(rs.TTL))
			}
			if got := values(rs); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("values = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSyncUpsertDoesNotMutateInput(t *testing.T) {
	ips := []string{"b", "a", "a"}
	if err := newTestRoute53(&fakeRoute53{}).Sync(context.Background(), models.TypeA, ips); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ips, []string{"b", "a", "a"}) {
		t.Errorf("input mutated: %v", ips)
	}
}

func TestSyncUnsupportedType(t *testing.T) {
	api := &fakeRoute53{}
	if err := newTestRoute53(api).Sync(context.Background(), "TXT", []string{"x"}); err == nil {
		t.Fatal("want error for unsupported type")
	}
	if len(api.lists)+len(api.changes) != 0 {
		t.Error("no API call expected")
	}
}

func TestSyncDeleteUsesLiveValues(t *testing.T) {
	api := &fakeRoute53{
		listFn: func(context.Context, int) (*route53.ListResourceRecordSetsOutput, error) {
			// Live TTL and values differ from the configured ones, and the
			// name comes back FQDN with a trailing dot.
			return liveSet("home.example.com.", types.RRTypeA, 300, "198.51.100.7", "192.0.2.10"), nil
		},
	}
	for _, ips := range [][]string{nil, {}} {
		api.lists, api.changes = nil, nil
		if err := newTestRoute53(api).Sync(context.Background(), models.TypeA, ips); err != nil {
			t.Fatalf("Sync: %v", err)
		}
		if len(api.lists) != 1 {
			t.Fatalf("list calls = %d, want 1", len(api.lists))
		}
		li := api.lists[0]
		if aws.ToString(li.HostedZoneId) != testZone || aws.ToString(li.StartRecordName) != testName ||
			li.StartRecordType != types.RRTypeA || aws.ToInt32(li.MaxItems) != 1 {
			t.Errorf("unexpected list request: %+v", li)
		}
		if len(api.changes) != 1 {
			t.Fatalf("change calls = %d, want 1", len(api.changes))
		}
		ch := onlyChange(t, api.changes[0])
		if ch.Action != types.ChangeActionDelete {
			t.Errorf("action = %s, want DELETE", ch.Action)
		}
		rs := ch.ResourceRecordSet
		if aws.ToInt64(rs.TTL) != 300 {
			t.Errorf("ttl = %d, want live 300", aws.ToInt64(rs.TTL))
		}
		if got, want := values(rs), []string{"198.51.100.7", "192.0.2.10"}; !reflect.DeepEqual(got, want) {
			t.Errorf("values = %v, want live %v", got, want)
		}
		if rs.Type != types.RRTypeA {
			t.Errorf("type = %s", rs.Type)
		}
	}
}

func TestSyncDeleteAAAA(t *testing.T) {
	api := &fakeRoute53{
		listFn: func(context.Context, int) (*route53.ListResourceRecordSetsOutput, error) {
			return liveSet("home.example.com.", types.RRTypeAaaa, 60, "2001:db8::1"), nil
		},
	}
	if err := newTestRoute53(api).Sync(context.Background(), models.TypeAAAA, nil); err != nil {
		t.Fatal(err)
	}
	if api.lists[0].StartRecordType != types.RRTypeAaaa {
		t.Errorf("list type = %s", api.lists[0].StartRecordType)
	}
	ch := onlyChange(t, api.changes[0])
	if ch.Action != types.ChangeActionDelete || ch.ResourceRecordSet.Type != types.RRTypeAaaa {
		t.Errorf("unexpected change %+v", ch)
	}
}

func TestSyncDeleteAbsent(t *testing.T) {
	tests := []struct {
		name string
		out  *route53.ListResourceRecordSetsOutput
	}{
		{"empty list", &route53.ListResourceRecordSetsOutput{}},
		{"different name", liveSet("zzz.example.com.", types.RRTypeA, 60, "192.0.2.10")},
		{"different type", liveSet("home.example.com.", types.RRTypeAaaa, 60, "2001:db8::1")},
		{"longer name", liveSet("sub.home.example.com.", types.RRTypeA, 60, "192.0.2.10")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			api := &fakeRoute53{
				listFn: func(context.Context, int) (*route53.ListResourceRecordSetsOutput, error) { return tc.out, nil },
			}
			if err := newTestRoute53(api).Sync(context.Background(), models.TypeA, nil); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			if len(api.lists) != 1 {
				t.Errorf("list calls = %d, want 1", len(api.lists))
			}
			if len(api.changes) != 0 {
				t.Errorf("change calls = %d, want 0", len(api.changes))
			}
		})
	}
}

func TestSyncDeleteInvalidChangeBatchRetries(t *testing.T) {
	api := &fakeRoute53{
		listFn: func(_ context.Context, n int) (*route53.ListResourceRecordSetsOutput, error) {
			if n == 0 {
				return liveSet("home.example.com.", types.RRTypeA, 60, "192.0.2.10"), nil
			}
			return liveSet("home.example.com.", types.RRTypeA, 120, "192.0.2.11"), nil
		},
		changeFn: func(_ context.Context, n int) error {
			if n == 0 {
				return &types.InvalidChangeBatch{Message: aws.String("values do not match")}
			}
			return nil
		},
	}
	if err := newTestRoute53(api).Sync(context.Background(), models.TypeA, nil); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if len(api.lists) != 2 || len(api.changes) != 2 {
		t.Fatalf("lists=%d changes=%d, want 2 and 2", len(api.lists), len(api.changes))
	}
	rs := onlyChange(t, api.changes[1]).ResourceRecordSet
	if aws.ToInt64(rs.TTL) != 120 || !reflect.DeepEqual(values(rs), []string{"192.0.2.11"}) {
		t.Errorf("retry did not use re-listed values: ttl=%d values=%v", aws.ToInt64(rs.TTL), values(rs))
	}
}

func TestSyncDeleteInvalidChangeBatchTwice(t *testing.T) {
	api := &fakeRoute53{
		listFn: func(context.Context, int) (*route53.ListResourceRecordSetsOutput, error) {
			return liveSet("home.example.com.", types.RRTypeA, 60, "192.0.2.10"), nil
		},
		changeFn: func(context.Context, int) error { return &types.InvalidChangeBatch{} },
	}
	err := newTestRoute53(api).Sync(context.Background(), models.TypeA, nil)
	if err == nil {
		t.Fatal("want error")
	}
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode() != "InvalidChangeBatch" {
		t.Errorf("error not wrapped with API code: %v", err)
	}
	if len(api.lists) != 2 || len(api.changes) != 2 {
		t.Errorf("lists=%d changes=%d, want exactly one retry (2 and 2)", len(api.lists), len(api.changes))
	}
}

func TestSyncDeleteInvalidChangeBatchThenGone(t *testing.T) {
	api := &fakeRoute53{
		listFn: func(_ context.Context, n int) (*route53.ListResourceRecordSetsOutput, error) {
			if n == 0 {
				return liveSet("home.example.com.", types.RRTypeA, 60, "192.0.2.10"), nil
			}
			return &route53.ListResourceRecordSetsOutput{}, nil
		},
		changeFn: func(context.Context, int) error { return &types.InvalidChangeBatch{} },
	}
	if err := newTestRoute53(api).Sync(context.Background(), models.TypeA, nil); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if len(api.changes) != 1 {
		t.Errorf("changes = %d, want 1", len(api.changes))
	}
}

func TestSyncUpsertInvalidChangeBatchNotRetried(t *testing.T) {
	api := &fakeRoute53{changeFn: func(context.Context, int) error { return &types.InvalidChangeBatch{} }}
	if err := newTestRoute53(api).Sync(context.Background(), models.TypeA, []string{"192.0.2.10"}); err == nil {
		t.Fatal("want error")
	}
	if len(api.changes) != 1 || len(api.lists) != 0 {
		t.Errorf("changes=%d lists=%d, want 1 and 0", len(api.changes), len(api.lists))
	}
}

func TestSyncErrorsWrapped(t *testing.T) {
	tests := []struct {
		name     string
		api      *fakeRoute53
		ips      []string
		wantCode string
	}{
		{
			name: "upsert",
			api:  &fakeRoute53{changeFn: func(context.Context, int) error { return apiError("AccessDenied") }},
			ips:  []string{"192.0.2.10"}, wantCode: "AccessDenied",
		},
		{
			name: "list",
			api: &fakeRoute53{listFn: func(context.Context, int) (*route53.ListResourceRecordSetsOutput, error) {
				return nil, apiError("NoSuchHostedZone")
			}},
			wantCode: "NoSuchHostedZone",
		},
		{
			name: "delete",
			api: &fakeRoute53{
				listFn: func(context.Context, int) (*route53.ListResourceRecordSetsOutput, error) {
					return liveSet("home.example.com.", types.RRTypeA, 60, "192.0.2.10"), nil
				},
				changeFn: func(context.Context, int) error { return apiError("Throttling") },
			},
			wantCode: "Throttling",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := newTestRoute53(tc.api).Sync(context.Background(), models.TypeA, tc.ips)
			if err == nil {
				t.Fatal("want error")
			}
			var apiErr smithy.APIError
			if !errors.As(err, &apiErr) || apiErr.ErrorCode() != tc.wantCode {
				t.Errorf("errors.As APIError failed or wrong code: %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantCode) {
				t.Errorf("error %q does not mention code %q", err, tc.wantCode)
			}
			if !strings.Contains(err.Error(), "route53") {
				t.Errorf("error %q lacks context", err)
			}
			if tc.name == "delete" && len(tc.api.lists) != 1 {
				t.Errorf("non-InvalidChangeBatch error must not re-list, lists=%d", len(tc.api.lists))
			}
		})
	}
}

func TestSyncContextCancel(t *testing.T) {
	block := func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	tests := []struct {
		name string
		api  *fakeRoute53
		ips  []string
	}{
		{"upsert", &fakeRoute53{changeFn: func(ctx context.Context, _ int) error { return block(ctx) }}, []string{"192.0.2.10"}},
		{"list", &fakeRoute53{listFn: func(ctx context.Context, _ int) (*route53.ListResourceRecordSetsOutput, error) {
			return nil, block(ctx)
		}}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			go func() {
				time.Sleep(20 * time.Millisecond)
				cancel()
			}()
			err := newTestRoute53(tc.api).Sync(ctx, models.TypeA, tc.ips)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want context.Canceled", err)
			}
		})
	}
}

func TestSyncPerCallTimeout(t *testing.T) {
	api := &fakeRoute53{changeFn: func(ctx context.Context, _ int) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	r := newTestRoute53(api)
	r.timeout = 20 * time.Millisecond
	err := r.Sync(context.Background(), models.TypeA, []string{"192.0.2.10"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want context.DeadlineExceeded", err)
	}
}

func TestNormalizeIPs(t *testing.T) {
	tests := []struct {
		in, want []string
	}{
		{nil, []string{}},
		{[]string{""}, []string{}},
		{[]string{"b", "a", "b", "a", "c"}, []string{"a", "b", "c"}},
		{[]string{"x"}, []string{"x"}},
	}
	for _, tc := range tests {
		if got := normalizeIPs(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("normalizeIPs(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestSameNameCSV checks Route 53 name matching against testdata/route53_names_test.csv.
func TestSameNameCSV(t *testing.T) {
	f, err := os.Open("testdata/route53_names_test.csv")
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	for i, row := range rows[1:] {
		want, err := strconv.ParseBool(row[2])
		if err != nil {
			t.Fatalf("row %d: bad Match %q", i+2, row[2])
		}
		if got := sameName(row[0], row[1]); got != want {
			t.Errorf("row %d: sameName(%q, %q) = %v, want %v", i+2, row[0], row[1], got, want)
		}
	}
}

func TestSyncDeleteWildcardName(t *testing.T) {
	api := &fakeRoute53{
		listFn: func(context.Context, int) (*route53.ListResourceRecordSetsOutput, error) {
			return liveSet(`\052.example.com.`, types.RRTypeA, 60, "192.0.2.10"), nil
		},
	}
	r := NewRoute53WithAPI(api, &Config{DNSZone: testZone, DNSName: "*.example.com", DNSTTL: 60})
	if err := r.Sync(context.Background(), models.TypeA, nil); err != nil {
		t.Fatal(err)
	}
	if len(api.changes) != 1 {
		t.Fatalf("changes = %d, want 1", len(api.changes))
	}
	if got := aws.ToString(onlyChange(t, api.changes[0]).ResourceRecordSet.Name); got != `\052.example.com.` {
		t.Errorf("delete name = %q, want live name", got)
	}
}
