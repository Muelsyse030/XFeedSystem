package cursor

import "testing"

func TestForYouCursorRoundTrip(t *testing.T) {
	cases := []ForYouCursor{
		{SessionID: "0123456789abcdef", Round: 1, Offset: 24},
		{SessionID: "new", Round: 1},
		{SessionID: "new", Round: 2},
		{Seed: ^uint64(0), Round: 3, After: 0xfeed},
	}
	for _, want := range cases {
		encoded := EncodeForYouCursor(want)
		if got, ok := ParseForYouCursor(encoded); !ok || got != want {
			t.Errorf("%s: got %+v, valid=%v; want %+v", encoded, got, ok, want)
		}
	}
	for _, invalid := range []string{"", "12.0000_0", "junk", "u1.new.1.2", "u1.0123456789abcdeX.1.0", "u1.0123456789abcdef.1.-1", "a1.fake.1.0", "a1.a.0.0", "a1.0.256.0"} {
		if _, ok := ParseForYouCursor(invalid); ok {
			t.Errorf("accepted invalid cursor %q", invalid)
		}
	}
}
