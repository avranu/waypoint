package kernel

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"testing"
	"time"
)

func TestValueHelpers(t *testing.T) {
	s := "x"
	n := int64(4)
	for _, tc := range []struct {
		name      string
		got, want any
	}{
		{"FirstNonEmpty a", FirstNonEmpty("a", "b"), "a"},
		{"FirstNonEmpty b", FirstNonEmpty("", "b"), "b"},
		{"TrimDeref nil", TrimDeref(nil), ""},
		{"TrimDeref trims", TrimDeref(&[]string{" x "}[0]), "x"},
		{"Ptr", *Ptr(s), "x"},
		{"NullInt nil", NullInt(nil), nil},
		{"NullInt set", NullInt(&n), int64(4)},
		{"BoolInt true", BoolInt(true), 1},
		{"BoolInt false", BoolInt(false), 0},
		{"MillisToTime", MillisToTime(1500), time.Unix(1, 5e8).UTC()},
		{"Itoa64", Itoa64(-12), "-12"},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, tc.got, tc.want)
		}
	}
}

func TestSHAAndCountHelpers(t *testing.T) {
	for _, tc := range []struct {
		name      string
		got, want any
	}{
		{"ShortSHA long", ShortSHA("0123456789"), "0123456"},
		{"ShortSHA short", ShortSHA("012"), "012"},
		{"SameSHA prefix", SameSHA("ABCdef123", "abcd"), true},
		{"SameSHA other way", SameSHA("abcd", "abcdef"), true},
		{"SameSHA differ", SameSHA("abc", "abd"), false},
		{"SameSHA empty", SameSHA("", ""), false},
		{"PluralS one", PluralS(1), ""},
		{"PluralS many", PluralS(2), "s"},
		{"PluralS zero", PluralS(0), "s"},
		{"CountNoun one", CountNoun(1, "run"), "1 run"},
		{"CountNoun many", CountNoun(3, "run"), "3 runs"},
		{"TruncateBytes fits", TruncateBytes("abc", 3), "abc"},
		{"TruncateBytes cuts", TruncateBytes("abcdefgh", 6), "abc…"},
		{"TruncateBytes mid rune", TruncateBytes("aéééé", 6), "aé…"},
		{"TruncateBytes only the ellipsis", TruncateBytes("hello", 3), "…"},
		{"TruncateBytes under the ellipsis", TruncateBytes("hello", 2), ""},
		{"TruncateBytes one", TruncateBytes("hello", 1), ""},
		{"TruncateBytes zero", TruncateBytes("hello", 0), ""},
		{"TruncateBytes negative", TruncateBytes("hello", -1), ""},
		{"TruncateBytes short enough", TruncateBytes("hi", 2), "hi"},
		{"ClipRunes fits", ClipRunes("abc", 3), "abc"},
		{"ClipRunes cuts", ClipRunes("abcdef", 4), "abc…"},
		{"ClipRunes one", ClipRunes("abcdef", 1), "…"},
		{"ClipRunes zero", ClipRunes("abcdef", 0), ""},
		{"ClipRunes negative", ClipRunes("abcdef", -1), ""},
		{"ClipRunes empty, negative", ClipRunes("", -1), ""},
		{"Excerpt one", Excerpt("abcdef", 1), "…"},
		{"Excerpt zero", Excerpt("abcdef", 0), ""},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, tc.got, tc.want)
		}
	}
}

func TestNullPtrHelpers(t *testing.T) {
	if got := PtrInt(sql.NullInt64{}); got != nil {
		t.Errorf("PtrInt(invalid) = %v, want nil", *got)
	}
	if got := PtrInt(sql.NullInt64{Int64: 42, Valid: true}); got == nil || *got != 42 {
		t.Errorf("PtrInt(42) = %v, want 42", got)
	}

	if got := PtrStr(sql.NullString{}); got != nil {
		t.Errorf("PtrStr(invalid) = %v, want nil", *got)
	}
	if got := PtrStr(sql.NullString{String: "hi", Valid: true}); got == nil || *got != "hi" {
		t.Errorf("PtrStr(hi) = %v, want hi", got)
	}

	if got := PtrFloat(sql.NullFloat64{}); got != nil {
		t.Errorf("PtrFloat(invalid) = %v, want nil", *got)
	}
	if got := PtrFloat(sql.NullFloat64{Float64: 3.5, Valid: true}); got == nil || *got != 3.5 {
		t.Errorf("PtrFloat(3.5) = %v, want 3.5", got)
	}
}

func TestOptJSON(t *testing.T) {
	type payload struct {
		Name Opt[string] `json:"name"`
		Num  Opt[int]    `json:"num"`
	}

	var absent payload
	if err := json.Unmarshal([]byte(`{}`), &absent); err != nil {
		t.Fatalf("unmarshal absent: %v", err)
	}
	if absent.Name.Set || absent.Name.Value != nil {
		t.Errorf("absent: got %+v, want unset", absent.Name)
	}

	var nullField payload
	if err := json.Unmarshal([]byte(`{"name":null}`), &nullField); err != nil {
		t.Fatalf("unmarshal null: %v", err)
	}
	if !nullField.Name.Set || nullField.Name.Value != nil {
		t.Errorf("null: got %+v, want Set=true Value=nil", nullField.Name)
	}

	var present payload
	if err := json.Unmarshal([]byte(`{"name":"alice","num":7}`), &present); err != nil {
		t.Fatalf("unmarshal present: %v", err)
	}
	if !present.Name.Set || present.Name.Value == nil || *present.Name.Value != "alice" {
		t.Errorf("present name: got %+v", present.Name)
	}
	if !present.Num.Set || present.Num.Value == nil || *present.Num.Value != 7 {
		t.Errorf("present num: got %+v", present.Num)
	}

	var bad payload
	if err := json.Unmarshal([]byte(`{"num":"not-an-int"}`), &bad); err == nil {
		t.Error("expected error unmarshaling wrong type into Opt[int]")
	}

	s := Some("ok")
	if !s.Set || s.Value == nil || *s.Value != "ok" {
		t.Errorf("Some: got %+v", s)
	}
	n := Null[string]()
	if !n.Set || n.Value != nil {
		t.Errorf("Null: got %+v", n)
	}
}

func TestQueryIDs(t *testing.T) {
	k := newKernel(t)
	ctx := context.Background()

	ids, err := QueryIDs(ctx, k.DB.R, `WITH v(id) AS (VALUES (10), (20), (30)) SELECT id FROM v WHERE id >= ? ORDER BY id`, 15)
	if err != nil {
		t.Fatalf("QueryIDs: %v", err)
	}
	if !slices.Equal(ids, []int64{20, 30}) {
		t.Errorf("QueryIDs = %v, want [20 30]", ids)
	}

	empty, err := QueryIDs(ctx, k.DB.R, `WITH v(id) AS (VALUES (10)) SELECT id FROM v WHERE id > 100`)
	if err != nil {
		t.Fatalf("QueryIDs empty: %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("QueryIDs empty = %v, want empty", empty)
	}

	if _, err := QueryIDs(ctx, k.DB.R, `SELECT * FROM no_such_table`); err == nil {
		t.Error("QueryIDs invalid SQL: expected error")
	}
}
