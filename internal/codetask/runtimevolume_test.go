package codetask

import "testing"

func TestRuntimeVolumeName(t *testing.T) {
	for _, test := range []struct{ runtime, version, want string }{
		{"n8n-js", "2.42.0", "code-runtime-n8n-js-2.42.0"},
		// The example of docs/code-runtime-volume.md.
		{"n8n-js", "2.42.0-RC.1+build5", "code-runtime-n8n-js-2.42.0-rc.1_build5"},
		{"n8n-python", "1.0.0+A+B", "code-runtime-n8n-python-1.0.0_a_b"},
	} {
		if got := RuntimeVolumeName(test.runtime, test.version); got != test.want {
			t.Errorf("RuntimeVolumeName(%q, %q) = %q, want %q", test.runtime, test.version, got, test.want)
		}
	}
}
