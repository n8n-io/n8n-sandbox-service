package sandboxkind

import "testing"

func TestParse(t *testing.T) {
	for _, testCase := range []struct {
		text    string
		want    string
		wantErr bool
	}{
		{text: "general", want: "general"},
		{text: " code , general ,", want: "code,general"},
		{text: "code,code", want: "code"},
		{text: "", wantErr: true},
		{text: " , ", wantErr: true},
		{text: "Code", wantErr: true},
	} {
		kinds, err := Parse(testCase.text)
		if testCase.wantErr {
			if err == nil {
				t.Errorf("Parse(%q) = %v, want an error", testCase.text, kinds)
			}
			continue
		}
		if err != nil || kinds.String() != testCase.want {
			t.Errorf("Parse(%q) = %v, %v, want %q", testCase.text, kinds, err, testCase.want)
		}
	}
}

func TestValid(t *testing.T) {
	for _, kind := range All() {
		if !kind.Valid() {
			t.Errorf("%q is not valid", kind)
		}
	}
	for _, kind := range []Kind{"", "Code", "other"} {
		if kind.Valid() {
			t.Errorf("%q is valid", kind)
		}
	}
}
