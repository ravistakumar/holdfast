package main

import (
	"strings"
	"testing"
	"time"
)

func TestParseRetention(t *testing.T) {
	ok := []struct {
		every, forDur, records string
		wantEvery              int
		wantFor                time.Duration
		wantRecords            uint64
	}{
		{"10000", "all", "all", 10000, 0, 0},
		{"off", "all", "all", -1, 0, 0},
		{"500", "30d", "all", 500, 30 * 24 * time.Hour, 0},
		{"500", "12h", "100000", 500, 12 * time.Hour, 100000},
		{"7", "", "", 7, 0, 0},
	}
	for _, tc := range ok {
		every, d, n, err := parseRetention(settings{snapshotEvery: tc.every, retainFor: tc.forDur, retainRecords: tc.records})
		if err != nil || every != tc.wantEvery || d != tc.wantFor || n != tc.wantRecords {
			t.Errorf("%+v: got %d %v %d %v", tc, every, d, n, err)
		}
	}
	bad := []struct{ every, forDur, records, mention string }{
		{"-3", "all", "all", "--snapshot-every"},
		{"10000", "soon", "all", "--retain-for"},
		{"10000", "-1h", "all", "--retain-for"},
		{"10000", "all", "0", "--retain-records"},
		{"off", "30d", "all", "need snapshots"},
	}
	for _, tc := range bad {
		_, _, _, err := parseRetention(settings{snapshotEvery: tc.every, retainFor: tc.forDur, retainRecords: tc.records})
		if err == nil || !strings.Contains(err.Error(), tc.mention) {
			t.Errorf("%+v: error %v, want one mentioning %q", tc, err, tc.mention)
		}
	}
}
