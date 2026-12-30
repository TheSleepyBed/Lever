package sqlite

import (
	"path/filepath"
	"testing"
)

// The presets must reproduce the historical DSNs byte for byte:
// pragma order/spelling is part of each store's durability
// posture (state.db rollback journal vs memory WAL).
func TestPresetDSNs(t *testing.T) {
	cases := []struct {
		opts Options
		want string
	}{
		{Durable("storage"), "file:/d/state.db?_pragma=journal_mode(DELETE)&_pragma=busy_timeout(5000)&_pragma=cache_size(-2000)&_pragma=synchronous(FULL)&_pragma=foreign_keys(1)"},
		{Durable("state"), "file:/d/state.db?_pragma=journal_mode(DELETE)&_pragma=busy_timeout(5000)&_pragma=cache_size(-2000)&_pragma=synchronous(FULL)&_pragma=foreign_keys(1)"},
		{Index(), "file:/d/state.db?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=cache_size(-2000)&_pragma=synchronous(NORMAL)"},
		{ReadOnlySource(), "file:/d/state.db?mode=ro&_pragma=busy_timeout(5000)"},
	}
	for _, c := range cases {
		if got := c.opts.dsn("/d/state.db"); got != c.want {
			t.Fatalf("dsn %q, want %q", got, c.want)
		}
	}
}

func TestOpenDurableRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	db, err := Open(path, Durable("storage"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t(v TEXT); INSERT INTO t VALUES('x')`); err != nil {
		t.Fatal(err)
	}
	var v string
	if err := db.QueryRow(`SELECT v FROM t`).Scan(&v); err != nil || v != "x" {
		t.Fatalf("v=%q err=%v", v, err)
	}
	ro, err := Open(path, ReadOnlySource())
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if err := ro.QueryRow(`SELECT v FROM t`).Scan(&v); err != nil || v != "x" {
		t.Fatalf("ro v=%q err=%v", v, err)
	}
}
