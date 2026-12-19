package ingest

import (
	"bytes"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"
)

func TestParseNumber(t *testing.T) {
	cases := map[string]float64{
		"1250000":        1250000,
		"Rp 1.250.000":   1250000,
		"Rp1.250.000,50": 1250000.5,
		"1,250,000.75":   1250000.75,
		"12,5":           12.5,
		"12.5":           12.5,
		"(3.000)":        -3000,
		"-42":            -42,
		"15%":            15,
		"IDR 2.000":      2000,
	}
	for in, want := range cases {
		got, ok := ParseNumber(in)
		if !ok || got != want {
			t.Errorf("ParseNumber(%q) = %v, %v; want %v", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "abc", "Jakarta", "2026-01-02"} {
		if _, ok := ParseNumber(in); ok {
			t.Errorf("ParseNumber(%q) should fail", in)
		}
	}
}

func TestParseCSV(t *testing.T) {
	csv := "\ufeffTanggal;Outlet;Penjualan\n01/11/2026;Bandung;Rp 1.500.000\n02/11/2026;Jakarta;Rp 2.250.000\n\n03/11/2026;Bandung;\n"
	tables, err := Parse("sales.csv", strings.NewReader(csv), 1000)
	if err != nil {
		t.Fatal(err)
	}
	tb := tables[0]
	if tb.Name != "sales" || len(tb.Rows) != 3 {
		t.Fatalf("got name %q rows %d", tb.Name, len(tb.Rows))
	}
	wantTypes := []string{TypeDate, TypeText, TypeNumber}
	for i, c := range tb.Columns {
		if c.Type != wantTypes[i] {
			t.Errorf("column %s type %s, want %s", c.Name, c.Type, wantTypes[i])
		}
	}
	if tb.Rows[0][0] != "2026-11-01" || tb.Rows[1][2] != 2250000.0 || tb.Rows[2][2] != nil {
		t.Errorf("unexpected rows: %v", tb.Rows)
	}
}

func TestParseXLSX(t *testing.T) {
	f := excelize.NewFile()
	_ = f.SetSheetRow("Sheet1", "A1", &[]any{"Employee", "Department", "Overtime hours"})
	_ = f.SetSheetRow("Sheet1", "A2", &[]any{"Ani", "Kitchen", 12})
	_ = f.SetSheetRow("Sheet1", "A3", &[]any{"Budi", "Kitchen", 30.5})
	_, _ = f.NewSheet("Empty")
	var buf bytes.Buffer
	if err := f.Write(&buf); err != nil {
		t.Fatal(err)
	}
	tables, err := Parse("hr.xlsx", &buf, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(tables) != 1 {
		t.Fatalf("want 1 table (empty sheet skipped), got %d", len(tables))
	}
	tb := tables[0]
	if tb.Columns[2].Type != TypeNumber || tb.Rows[1][2] != 30.5 {
		t.Errorf("unexpected: %+v %v", tb.Columns, tb.Rows)
	}
}

func TestDuplicateAndBlankHeaders(t *testing.T) {
	tables, err := Parse("x.csv", strings.NewReader("a,,a\n1,2,3\n"), 10)
	if err != nil {
		t.Fatal(err)
	}
	got := []string{tables[0].Columns[0].Name, tables[0].Columns[1].Name, tables[0].Columns[2].Name}
	if got[0] != "a" || got[1] != "column_2" || got[2] != "a_2" {
		t.Errorf("headers = %v", got)
	}
}
