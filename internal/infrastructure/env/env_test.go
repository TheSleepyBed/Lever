package env

import "testing"

func TestGetLookupIsSetFirst(t *testing.T) {
	t.Setenv("LEVER_TEST_ENV_A", "va")
	t.Setenv("LEVER_TEST_ENV_EMPTY", "")
	if Get("LEVER_TEST_ENV_A") != "va" || Get("LEVER_TEST_ENV_ABSENT_XYZ") != "" || Get("") != "" {
		t.Fatal("Get semantics drifted from os.Getenv")
	}
	if v, ok := Lookup("LEVER_TEST_ENV_EMPTY"); v != "" || !ok {
		t.Fatalf("Lookup set-but-empty = %q,%v", v, ok)
	}
	if _, ok := Lookup("LEVER_TEST_ENV_ABSENT_XYZ"); ok {
		t.Fatal("Lookup absent reported set")
	}
	if !IsSet("LEVER_TEST_ENV_A") || IsSet("LEVER_TEST_ENV_EMPTY") || IsSet("") {
		t.Fatal("IsSet wrong")
	}
	if First("LEVER_TEST_ENV_EMPTY", "LEVER_TEST_ENV_A") != "va" || First("LEVER_TEST_ENV_EMPTY") != "" {
		t.Fatal("First wrong")
	}
	// Live reads: a value set after package init is visible.
	t.Setenv("LEVER_TEST_ENV_LATE", "late")
	if Get("LEVER_TEST_ENV_LATE") != "late" {
		t.Fatal("env reads must not be cached")
	}
}
