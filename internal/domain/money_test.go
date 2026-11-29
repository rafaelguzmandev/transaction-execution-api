package domain

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
)

func TestParseMoney_FR01_AcceptsValidAmounts(t *testing.T) {
	tests := []struct {
		in   string
		want Money
	}{
		{"0", 0},
		{"0.0", 0},
		{"0.00", 0},
		{"-0", 0},
		{"-0.00", 0},
		{"1", 100},
		{"1.5", 150},
		{"1.50", 150},
		{"0.01", 1},
		{"0.1", 10},
		{"-0.01", -1},
		{"1500", 150000},
		{"1500.00", 150000},
		{"250.50", 25050},
		{"10000.00", 1000000},
		{"10000.01", 1000001},
		{"-42.07", -4207},
		{"10000000.00", 1000000000},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseMoney(tt.in)
			if err != nil {
				t.Fatalf("ParseMoney(%q) error = %v, want nil", tt.in, err)
			}
			if got != tt.want {
				t.Errorf("ParseMoney(%q) = %d cents, want %d", tt.in, int64(got), int64(tt.want))
			}
		})
	}
}

// The business rules compare cents, so the boundaries must parse to exact
// integers: 1.00 and 1.01 differ by exactly one cent, never by a float epsilon.
func TestParseMoney_FR03_BoundaryAmountsAreExactCents(t *testing.T) {
	tests := []struct {
		in   string
		want Money
	}{
		{"0.99", 99},
		{"1.00", 100},
		{"1.01", 101},
		{"0.29", 29},  // 0.29 * 100 = 28.999999999999996 in float64.
		{"1.15", 115}, // 1.15 * 100 = 114.99999999999999 in float64.
		{"10000.01", 1000001},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseMoney(tt.in)
			if err != nil {
				t.Fatalf("ParseMoney(%q) error = %v", tt.in, err)
			}
			if got != tt.want {
				t.Errorf("ParseMoney(%q) = %d cents, want %d", tt.in, int64(got), int64(tt.want))
			}
		})
	}
}

func TestParseMoney_FR01_RejectsInvalidFormats(t *testing.T) {
	tests := []struct {
		name string
		in   string
	}{
		{"empty", ""},
		{"only minus", "-"},
		{"plus sign", "+1.00"},
		{"three decimals", "10.001"},
		{"three decimals all zero", "10.000"},
		{"many decimals", "1.123456789"},
		{"trailing dot", "1."},
		{"leading dot", ".50"},
		{"minus leading dot", "-.5"},
		{"leading zero", "01"},
		{"leading zeros with decimals", "00.50"},
		{"negative leading zero", "-01.00"},
		{"exponent lower", "1e2"},
		{"exponent upper", "1E2"},
		{"exponent with decimals", "1.5e+2"},
		{"exponent negative", "15e-1"},
		{"quoted string", `"1500.00"`},
		{"null", "null"},
		{"bool", "true"},
		{"letters", "abc"},
		{"hex", "0x10"},
		{"comma thousands", "10,000.00"},
		{"underscore", "10_000"},
		{"leading space", " 1.00"},
		{"trailing space", "1.00 "},
		{"double minus", "--1"},
		{"double dot", "1..0"},
		{"two dots", "1.0.0"},
		{"NaN", "NaN"},
		{"Infinity", "Infinity"},
		{"unicode digit", "١"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseMoney(tt.in)
			if !errors.Is(err, ErrInvalidMoney) {
				t.Fatalf("ParseMoney(%q) = (%d, %v), want ErrInvalidMoney", tt.in, int64(got), err)
			}
		})
	}
}

func TestParseMoney_FR01_Int64Boundaries(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    Money
		wantErr bool
	}{
		{"max int64 cents", "92233720368547758.07", math.MaxInt64, false},
		{"min int64 cents", "-92233720368547758.08", math.MinInt64, false},
		{"max without cents", "92233720368547758", 9223372036854775800, false},
		{"max plus one cent", "92233720368547758.08", 0, true},
		{"min minus one cent", "-92233720368547758.09", 0, true},
		{"max plus one unit", "92233720368547759", 0, true},
		{"one more integer digit", "922337203685477580", 0, true},
		{"uint64 max as units", "18446744073709551615", 0, true},
		{"uint64 overflow wraps to small", "18446744073709551616.00", 0, true},
		{"huge", "1" + strings.Repeat("0", 400), 0, true},
		{"huge negative", "-9" + strings.Repeat("9", 400) + ".99", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseMoney(tt.in)
			if tt.wantErr {
				if !errors.Is(err, ErrInvalidMoney) {
					t.Fatalf("ParseMoney(%.40q) = (%d, %v), want ErrInvalidMoney", tt.in, int64(got), err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseMoney(%q) error = %v", tt.in, err)
			}
			if got != tt.want {
				t.Errorf("ParseMoney(%q) = %d, want %d", tt.in, int64(got), int64(tt.want))
			}
		})
	}
}

func TestMoney_FR01_StringAlwaysHasTwoDecimals(t *testing.T) {
	tests := []struct {
		in   Money
		want string
	}{
		{0, "0.00"},
		{1, "0.01"},
		{10, "0.10"},
		{100, "1.00"},
		{150000, "1500.00"},
		{25050, "250.50"},
		{-1, "-0.01"},
		{-4207, "-42.07"},
		{-100, "-1.00"},
		{math.MaxInt64, "92233720368547758.07"},
		{math.MinInt64, "-92233720368547758.08"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			if got := tt.in.String(); got != tt.want {
				t.Errorf("Money(%d).String() = %q, want %q", int64(tt.in), got, tt.want)
			}
		})
	}
}

func TestMoney_FR01_MarshalJSON(t *testing.T) {
	type dto struct {
		Amount  Money  `json:"amount"`
		Balance *Money `json:"balance"`
	}
	balance := Money(-50)
	got, err := json.Marshal(dto{Amount: 150000, Balance: &balance})
	if err != nil {
		t.Fatalf("json.Marshal error = %v", err)
	}
	const want = `{"amount":1500.00,"balance":-0.50}`
	if string(got) != want {
		t.Errorf("json.Marshal = %s, want %s", got, want)
	}
}

func TestMoney_FR01_UnmarshalJSON(t *testing.T) {
	type dto struct {
		Amount *Money `json:"amount"`
	}
	tests := []struct {
		name    string
		body    string
		want    Money
		wantErr bool
	}{
		{"decimal number", `{"amount": 1500.00}`, 150000, false},
		{"integer number", `{"amount": 1500}`, 150000, false},
		{"negative balance", `{"amount": -12.30}`, -1230, false},
		{"precision float64 would lose", `{"amount": 0.29}`, 29, false},
		{"beyond float64 precision", `{"amount": 92233720368547758.07}`, math.MaxInt64, false},
		{"string", `{"amount": "1500.00"}`, 0, true},
		{"three decimals", `{"amount": 10.001}`, 0, true},
		{"three zero decimals", `{"amount": 10.000}`, 0, true},
		{"exponent", `{"amount": 1.5e3}`, 0, true},
		{"overflow", `{"amount": 92233720368547758.08}`, 0, true},
		{"bool", `{"amount": true}`, 0, true},
		{"object", `{"amount": {}}`, 0, true},
		{"array", `{"amount": [1]}`, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var d dto
			err := json.Unmarshal([]byte(tt.body), &d)
			if tt.wantErr {
				if !errors.Is(err, ErrInvalidMoney) {
					t.Fatalf("json.Unmarshal(%s) error = %v, want ErrInvalidMoney", tt.body, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("json.Unmarshal(%s) error = %v", tt.body, err)
			}
			if d.Amount == nil || *d.Amount != tt.want {
				t.Fatalf("json.Unmarshal(%s) amount = %v, want %d", tt.body, d.Amount, int64(tt.want))
			}
		})
	}
}

// encoding/json resolves a JSON null into a nil *Money without calling
// UnmarshalJSON, so the handler sees a missing amount. When the method is
// called directly with null, it must still refuse it.
func TestMoney_FR01_UnmarshalJSONRejectsNull(t *testing.T) {
	var m Money = 7
	if err := m.UnmarshalJSON([]byte("null")); !errors.Is(err, ErrInvalidMoney) {
		t.Fatalf("UnmarshalJSON(null) error = %v, want ErrInvalidMoney", err)
	}
	if m != 7 {
		t.Errorf("UnmarshalJSON(null) modified the receiver: got %d", int64(m))
	}

	var d struct {
		Amount *Money `json:"amount"`
	}
	if err := json.Unmarshal([]byte(`{"amount": null}`), &d); err != nil {
		t.Fatalf("json.Unmarshal error = %v", err)
	}
	if d.Amount != nil {
		t.Errorf("null amount = %d, want nil pointer", int64(*d.Amount))
	}
}

// FuzzParseMoney checks that the parser never panics, that everything it
// accepts is a valid JSON number, and that parse -> format -> parse is stable.
func FuzzParseMoney(f *testing.F) {
	seeds := []string{
		"0", "-0", "1.00", "1.01", "0.29", "1500.00", "-42.07", "10.000", "1e2",
		"01", ".5", "1.", `"1"`, "null", "92233720368547758.07",
		"-92233720368547758.08", "92233720368547758.08", "18446744073709551616",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		m, err := ParseMoney(in)
		if err != nil {
			if !errors.Is(err, ErrInvalidMoney) {
				t.Fatalf("ParseMoney(%q) error = %v, not ErrInvalidMoney", in, err)
			}
			return
		}
		if !json.Valid([]byte(in)) {
			t.Fatalf("ParseMoney accepted %q, which is not valid JSON", in)
		}

		s := m.String()
		again, err := ParseMoney(s)
		if err != nil {
			t.Fatalf("ParseMoney(%q) = %d, but its String %q does not parse: %v", in, int64(m), s, err)
		}
		if again != m {
			t.Fatalf("round trip %q -> %d -> %q -> %d", in, int64(m), s, int64(again))
		}
		if again.String() != s {
			t.Fatalf("String is not canonical: %q vs %q", again.String(), s)
		}

		b, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("json.Marshal(%d) error = %v", int64(m), err)
		}
		var back Money
		if err := json.Unmarshal(b, &back); err != nil || back != m {
			t.Fatalf("JSON round trip of %d via %s = (%d, %v)", int64(m), b, int64(back), err)
		}
	})
}
