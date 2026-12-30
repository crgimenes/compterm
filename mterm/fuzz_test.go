package mterm

import (
	"strings"
	"testing"
)

// FuzzWrite guards the operator's session: a panic or a deadlock here takes
// down the whole process and leaves the host terminal in raw mode.
func FuzzWrite(f *testing.F) {
	seeds := []struct {
		before, after string
		rows, cols    byte
	}{
		{"\033[h\033[?h", "\033[l\033[?l", 10, 40},
		{"\033[100P\033[100M", "\033[100S\033[100T\033[100L\033[100X", 10, 40},
		{"\033[99999999999999999999S", "\033[99999999999999999999P", 10, 40},
		{"\033[100;200r\033[25;1H\n\n", "\033[100;200r\n\n", 10, 40},
		{"\033[?1049h\033[5;9r\033[9;1Hx\n", "\033[?1049l\n", 10, 40},
		{"text\033c", "\033[?1049h\033c\033[?1049l", 10, 40},
		{"\033[25;80H", "\033[5X", 5, 3},
		{"\033[25;80H\033[?1049h", "\033[?1049h\033[K\033[100P", 5, 3},
		{"", "\xe4\xb8\xad\033[K\033[1K\033[P", 25, 1},
	}
	for _, s := range seeds {
		f.Add([]byte(s.before), []byte(s.after), s.rows, s.cols)
	}

	f.Fuzz(func(_ *testing.T, before, after []byte, rows, cols byte) {
		tr := New(25, 80)
		_, _ = tr.Write(before)
		tr.Resize(int(rows), int(cols))
		_, _ = tr.Write(after)
		_ = tr.GetHistoryAsAnsi()
		_ = tr.GetScreenAsAnsi()
		_ = tr.GetModesAsAnsi()
	})
}

func TestOversizedCounts(t *testing.T) {
	const content = "aaaa\r\nbbbb\r\ncccc\033[2;3H"

	tests := []struct {
		name string
		seq  string
		want string
	}{
		{"delete chars", "\033[100P", "aaaa|bb|cccc"},
		{"delete lines keeps the lines above", "\033[100M", "aaaa||"},
		{"scroll up", "\033[100S", "||"},
		{"scroll down", "\033[100T", "||"},
		{"full reset", "\033c", "||"},
		{"mode without parameter", "\033[h\033[l", "aaaa|bbbb|cccc"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := New(3, 10)
			_, err := tr.Write([]byte(content + tt.seq))
			if err != nil {
				t.Fatal(err)
			}

			got := strings.ReplaceAll(string(tr.GetScreenAsAnsi()), "\r\n", "|")
			if got != tt.want {
				t.Fatalf("screen = %q, want %q", got, tt.want)
			}
		})
	}
}
