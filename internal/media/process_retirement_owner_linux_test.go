//go:build linux

package media

import (
	"bytes"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
)

func referenceParseConventionalProcessStat(pid int, data []byte) (conventionalProcessIdentity, byte, error) {
	if len(data) > 8192 {
		return conventionalProcessIdentity{}, 0, ErrProcessRetirementUnknown
	}
	end := strings.LastIndex(string(data), ") ")
	if end < 0 {
		return conventionalProcessIdentity{}, 0, ErrProcessRetirementUnknown
	}
	fields := strings.Fields(string(data[end+2:]))
	if len(fields) < 20 || len(fields[0]) != 1 {
		return conventionalProcessIdentity{}, 0, ErrProcessRetirementUnknown
	}
	identity := conventionalProcessIdentity{pid: pid}
	var err error
	identity.parent, err = strconv.Atoi(fields[1])
	if err == nil {
		identity.group, err = strconv.Atoi(fields[2])
	}
	if err == nil {
		identity.session, err = strconv.Atoi(fields[3])
	}
	if err == nil {
		identity.start, err = strconv.ParseUint(fields[19], 10, 64)
	}
	if err != nil || identity.start == 0 {
		return conventionalProcessIdentity{}, 0, ErrProcessRetirementUnknown
	}
	return identity, fields[0][0], nil
}

func TestParseConventionalProcessStatParity(t *testing.T) {
	cases := []struct {
		name string
		pid  int
		raw  []byte
	}{
		{
			name: "standard",
			pid:  1234,
			raw:  []byte("1234 (ffmpeg) S 100 1234 100 0 -1 4194304 123 0 0 0 10 20 0 0 20 0 4 0 987654321 100000 500 18446744073709551615 0 0 0 0 0 0 0 0 0 0 0 0 17 1 0 0 0 0 0\n"),
		},
		{
			name: "nested_parens_and_spaces",
			pid:  5678,
			raw:  []byte("5678 (foo (bar)) Z 42 5678 42 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 12345678901234 0 0\n"),
		},
		{
			name: "tricky_comm_with_paren_space",
			pid:  999,
			raw:  []byte("999 (a) b) (c) ) R 10 20 30 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 1\n"),
		},
		{
			name: "empty_comm",
			pid:  77,
			raw:  []byte("77 () X 1 2 3 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 42\n"),
		},
		{
			name: "extra_whitespace_and_max_uint64",
			pid:  88,
			raw:  []byte("88 (worker)  \t S   -1   +2   3  0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 18446744073709551615\n"),
		},
		{
			name: "zero_starttime_rejected",
			pid:  10,
			raw:  []byte("10 (proc) S 1 2 3 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0\n"),
		},
		{
			name: "uint64_overflow_rejected",
			pid:  11,
			raw:  []byte("11 (proc) S 1 2 3 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 18446744073709551616\n"),
		},
		{
			name: "signed_starttime_rejected",
			pid:  12,
			raw:  []byte("12 (proc) S 1 2 3 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 +100\n"),
		},
		{
			name: "too_few_fields",
			pid:  13,
			raw:  []byte("13 (proc) S 1 2 3 0 0 0 0 0 0 0 0 0 0 0 0 0 0\n"),
		},
		{
			name: "multi_byte_state_rejected",
			pid:  14,
			raw:  []byte("14 (proc) SS 1 2 3 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 100\n"),
		},
		{
			name: "missing_comm_terminator",
			pid:  15,
			raw:  []byte("15 (proc S 1 2 3 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 100\n"),
		},
		{
			name: "bad_ppid",
			pid:  16,
			raw:  []byte("16 (proc) S abc 2 3 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 100\n"),
		},
		{
			name: "oversized_rejected",
			pid:  17,
			raw:  append([]byte("17 (proc) S 1 2 3 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 100 "), bytes.Repeat([]byte("0"), 8200)...),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantID, wantState, wantErr := referenceParseConventionalProcessStat(tc.pid, tc.raw)
			gotID, gotState, gotErr := parseConventionalProcessStat(tc.pid, tc.raw)
			if (wantErr != nil) != (gotErr != nil) {
				t.Fatalf("err mismatch: got %v, want %v", gotErr, wantErr)
			}
			if wantErr != nil {
				if !errors.Is(gotErr, ErrProcessRetirementUnknown) {
					t.Fatalf("got err %v, want %v", gotErr, ErrProcessRetirementUnknown)
				}
				return
			}
			if gotID != wantID || gotState != wantState {
				t.Fatalf("got (%+v, %q), want (%+v, %q)", gotID, gotState, wantID, wantState)
			}
		})
	}
}

func TestReadConventionalProcessIdentitySelfMatchesProcStat(t *testing.T) {
	pid := os.Getpid()
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		t.Fatal(err)
	}
	wantID, _, err := referenceParseConventionalProcessStat(pid, raw)
	if err != nil {
		t.Fatal(err)
	}
	gotID, gotState, err := readConventionalProcessIdentity(pid)
	if err != nil {
		t.Fatal(err)
	}
	if gotID != wantID {
		t.Fatalf("readConventionalProcessIdentity(%d) = %+v, want %+v", pid, gotID, wantID)
	}
	if gotState == 0 {
		t.Fatal("expected non-zero state for self")
	}
}

func TestParsePositivePIDBytes(t *testing.T) {
	cases := []struct {
		in     string
		want   int
		wantOK bool
	}{
		{"1", 1, true},
		{"42", 42, true},
		{"123456", 123456, true},
		{"0", 0, false},
		{"-1", 0, false},
		{"+1", 0, false},
		{"", 0, false},
		{"self", 0, false},
		{"cpuinfo", 0, false},
		{"123a", 0, false},
		{"99999999999999999999999999999", 0, false},
	}
	for _, tc := range cases {
		got, ok := parsePositivePIDBytes([]byte(tc.in))
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("parsePositivePIDBytes(%q) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestParseConventionalProcessStatZeroAllocs(t *testing.T) {
	sample := []byte("5678 (foo (bar)) S 100 5678 100 0 -1 4194304 123 0 0 0 10 20 0 0 20 0 4 0 987654321 100000 500 18446744073709551615\n")
	allocs := testing.AllocsPerRun(200, func() {
		id, state, err := parseConventionalProcessStat(5678, sample)
		if err != nil || id.start != 987654321 || state != 'S' {
			t.Fatalf("unexpected parse result: (%+v, %q, %v)", id, state, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("parseConventionalProcessStat allocated %.2f allocs/op, want 0", allocs)
	}

	name := []byte("12345")
	pidAllocs := testing.AllocsPerRun(200, func() {
		pid, ok := parsePositivePIDBytes(name)
		if !ok || pid != 12345 {
			t.Fatalf("unexpected pid parse: (%d, %v)", pid, ok)
		}
	})
	if pidAllocs != 0 {
		t.Fatalf("parsePositivePIDBytes allocated %.2f allocs/op, want 0", pidAllocs)
	}
}

func BenchmarkParseConventionalProcessStat(b *testing.B) {
	sample := []byte("5678 (foo (bar)) S 100 5678 100 0 -1 4194304 123 0 0 0 10 20 0 0 20 0 4 0 987654321 100000 500 18446744073709551615 0 0 0 0 0 0 0 0 0 0 0 0 17 1 0 0 0 0 0\n")
	b.ReportAllocs()
	b.Run("byte_parser", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			id, state, err := parseConventionalProcessStat(5678, sample)
			if err != nil || id.start == 0 || state == 0 {
				b.Fatal(err)
			}
		}
	})
	b.Run("reference_strings_fields", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			id, state, err := referenceParseConventionalProcessStat(5678, sample)
			if err != nil || id.start == 0 || state == 0 {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkReadConventionalProcessIdentitySelf(b *testing.B) {
	pid := os.Getpid()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		id, _, err := readConventionalProcessIdentity(pid)
		if err != nil || id.pid != pid {
			b.Fatal(err)
		}
	}
}
