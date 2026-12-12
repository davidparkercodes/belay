package diffstat

import "testing"

func TestLines(t *testing.T) {
	cases := []struct {
		name           string
		old, new       string
		added, removed int
	}{
		{"create", "", "a\nb\nc\n", 3, 0},
		{"delete all", "a\nb\n", "", 0, 2},
		{"unchanged", "a\nb\n", "a\nb\n", 0, 0},
		{"edit one line", "a\nb\nc\n", "a\nB\nc\n", 1, 1},
		{"insert middle", "a\nc\n", "a\nb\nc\n", 1, 0},
		{"no trailing newline", "hello", "hello world", 1, 1},
		{"move block", "x\ny\nz\n", "z\nx\ny\n", 1, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			added, removed, ok := Lines([]byte(c.old), []byte(c.new))
			if !ok {
				t.Fatal("expected ok")
			}
			if added != c.added || removed != c.removed {
				t.Fatalf("got +%d -%d, want +%d -%d", added, removed, c.added, c.removed)
			}
		})
	}
}

func TestLinesSkipsBinary(t *testing.T) {
	if _, _, ok := Lines([]byte("a\x00b"), []byte("a")); ok {
		t.Fatal("binary input should not be counted")
	}
}
