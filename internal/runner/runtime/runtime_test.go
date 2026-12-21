package runtime

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestBlockEgress(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts *CreateOptions
		want bool
	}{
		{name: "nil", opts: nil, want: false},
		{name: "empty", opts: &CreateOptions{}, want: false},
		{name: "public", opts: &CreateOptions{Egress: EgressPublic}, want: false},
		{name: "bifrost", opts: &CreateOptions{Egress: EgressBifrost}, want: true},
		{name: "none", opts: &CreateOptions{Egress: EgressNone}, want: true},
	} {
		if got := tc.opts.BlockEgress(); got != tc.want {
			t.Errorf("%s: BlockEgress() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A value ParseEgress would have refused cannot be read as a policy.
func TestBlockEgressPanicsOnUnvalidatedValue(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("BlockEgress() did not panic")
		}
	}()
	(&CreateOptions{Egress: "allow-all"}).BlockEgress()
}

func FuzzParseCreateOptions(fuzz *testing.F) {
	fuzz.Add("")
	fuzz.Add(`{"egress":"bifrost"}`)
	fuzz.Add(`{"egress":"none"}`)
	fuzz.Add(`{"egress":"allow-all"}`)
	fuzz.Add(`{"egress":`)
	fuzz.Add(`{"volumes":[]}`)
	fuzz.Add(`{"volumes":[` + testVolumeJSON + `]}`)
	fuzz.Fuzz(func(t *testing.T, input string) {
		opts, err := ParseCreateOptions(input)
		if err != nil {
			return
		}
		if opts.Egress != EgressPublic && opts.Egress != EgressNone && opts.Egress != EgressBifrost {
			t.Fatalf("ParseCreateOptions(%q) accepted egress %q", input, opts.Egress)
		}
		encoded, err := json.Marshal(opts)
		if err != nil {
			t.Fatalf("marshal %+v: %v", opts, err)
		}
		again, err := ParseCreateOptions(string(encoded))
		if err != nil || !reflect.DeepEqual(again, opts) {
			t.Fatalf("ParseCreateOptions(%q) = %+v, %v; want %+v", encoded, again, err, opts)
		}
	})
}
