package compose

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestPairsMergeOrder(t *testing.T) {
	root, err := YAMLRoot([]byte("a: &a {x: 1, y: 1}\nb: &b {y: 2, z: 2}\nm:\n  <<: [*a, *b]\n  z: 3\n"))
	if err != nil {
		t.Fatal(err)
	}
	m := MapValue(root, "m")
	for k, want := range map[string]string{"x": "1", "y": "1", "z": "3", "nope": ""} {
		if got := Scalar(MapValue(m, k)); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if n := len(Pairs(m)); n != 3 {
		t.Errorf("%d pairs, want 3", n)
	}
}

// A container that can write its compose file could try to hang the page
// that reads it: a mapping that merges itself, or one that doubles at
// every level.
func TestPairsOnHostileFiles(t *testing.T) {
	var b strings.Builder
	b.WriteString("l0: &l0 {k: v}\n")
	for i := 1; i <= 60; i++ {
		fmt.Fprintf(&b, "l%d: &l%d {<<: [*l%d, *l%d]}\n", i, i, i-1, i-1)
	}
	b.WriteString("self: &self\n  <<: *self\n  k: v\n")
	done := make(chan string, 1)
	go func() {
		root, err := YAMLRoot([]byte(b.String()))
		if err != nil {
			done <- err.Error()
			return
		}
		done <- Scalar(MapValue(MapValue(root, "l60"), "k")) + Scalar(MapValue(MapValue(root, "self"), "k"))
	}()
	select {
	case got := <-done:
		if got != "vv" {
			t.Errorf("got %q", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still reading after 10s")
	}
}
