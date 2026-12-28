package ids

import "testing"

func TestSeededDeterministic(t *testing.T) {
	a, b := NewSeeded(7), NewSeeded(7)
	for i := 0; i < 10; i++ {
		x, y := a.New(), b.New()
		if x != y || !Valid(x) {
			t.Fatalf("%s vs %s", x, y)
		}
	}
	if !Valid(Crypto{}.New()) {
		t.Fatal("crypto id invalid")
	}
	if Valid("nope") || Valid("zzzzzzzz-zzzz-zzzz-zzzz-zzzzzzzzzzzz") {
		t.Fatal("validation too loose")
	}
}
