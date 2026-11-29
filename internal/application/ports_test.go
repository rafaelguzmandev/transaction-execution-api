package application

import "testing"

func TestPageWindow_FR10_Offset(t *testing.T) {
	tests := []struct {
		page, limit int
		want        Page
	}{
		{1, 20, Page{Offset: 0, Limit: 21}},
		{2, 20, Page{Offset: 20, Limit: 21}},
		{3, 100, Page{Offset: 200, Limit: 101}},
	}
	for _, tt := range tests {
		if got := pageWindow(tt.page, tt.limit); got != tt.want {
			t.Errorf("pageWindow(%d, %d) = %+v, want %+v", tt.page, tt.limit, got, tt.want)
		}
	}
}
