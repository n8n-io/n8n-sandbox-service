package envvar

import (
	"math"
	"strings"
	"testing"
	"time"
)

const name = "ENVVAR_TEST_VALUE"

func TestGetTrims(t *testing.T) {
	t.Setenv(name, "  value \n")
	if got := Get(name); got != "value" {
		t.Fatalf("Get = %q, want %q", got, "value")
	}
}

func TestStringKeepsDefaultWhenBlank(t *testing.T) {
	t.Setenv(name, "   ")
	got := "default"
	String(name, &got)
	if got != "default" {
		t.Fatalf("String = %q, want the default", got)
	}

	t.Setenv(name, " set ")
	String(name, &got)
	if got != "set" {
		t.Fatalf("String = %q, want %q", got, "set")
	}
}

func TestReadersKeepDefaultWhenUnset(t *testing.T) {
	t.Setenv(name, "")
	flag, number, duration := true, int64(7), time.Second
	for _, err := range []error{
		Bool(name, &flag),
		PositiveInt(name, &number),
		NonNegativeInt(name, &number),
		IntBetween(name, &number, 1, 10),
		PositiveDuration(name, &duration),
		NonNegativeDuration(name, &duration),
		DurationBetween(name, &duration, time.Second, time.Minute),
	} {
		if err != nil {
			t.Fatalf("unset variable: %v", err)
		}
	}
	if !flag || number != 7 || duration != time.Second {
		t.Fatalf("defaults changed: %v %d %s", flag, number, duration)
	}
}

func TestReadersParseTrimmedValues(t *testing.T) {
	t.Setenv(name, " 42 ")
	var number int
	if err := PositiveInt(name, &number); err != nil || number != 42 {
		t.Fatalf("PositiveInt = %d, %v", number, err)
	}

	t.Setenv(name, " 90s ")
	var duration time.Duration
	if err := PositiveDuration(name, &duration); err != nil || duration != 90*time.Second {
		t.Fatalf("PositiveDuration = %s, %v", duration, err)
	}

	t.Setenv(name, " false ")
	flag := true
	if err := Bool(name, &flag); err != nil || flag {
		t.Fatalf("Bool = %v, %v", flag, err)
	}
}

func TestReadersRefuseBadValues(t *testing.T) {
	cases := []struct {
		value string
		read  func() error
		want  string
	}{
		{"yes please", func() error { var flag bool; return Bool(name, &flag) }, "a boolean"},
		{"0", func() error { var number int; return PositiveInt(name, &number) }, "a positive integer"},
		{"abc", func() error { var number int64; return PositiveInt(name, &number) }, "a positive integer"},
		{"-1", func() error { var number int; return NonNegativeInt(name, &number) }, "a non-negative integer"},
		{"2147483648", func() error { var number int32; return NonNegativeInt(name, &number) }, "a non-negative integer"},
		{"11", func() error { var number int; return IntBetween(name, &number, 1, 10) }, "an integer between 1 and 10"},
		{"0s", func() error { var duration time.Duration; return PositiveDuration(name, &duration) }, "a positive duration"},
		{"10", func() error { var duration time.Duration; return PositiveDuration(name, &duration) }, "a positive duration"},
		{"-1s", func() error { var duration time.Duration; return NonNegativeDuration(name, &duration) }, "a non-negative duration"},
		{"2m", func() error {
			var duration time.Duration
			return DurationBetween(name, &duration, time.Second, time.Minute)
		}, "a duration between 1s and 1m0s"},
	}
	for _, tc := range cases {
		t.Setenv(name, tc.value)
		err := tc.read()
		if err == nil {
			t.Fatalf("%q: no error", tc.value)
		}
		if !strings.Contains(err.Error(), name+" must be "+tc.want) {
			t.Fatalf("%q: error %q does not say %q", tc.value, err, tc.want)
		}
	}
}

func TestBadValueLeavesDestination(t *testing.T) {
	t.Setenv(name, "-5")
	number := 3
	if err := PositiveInt(name, &number); err == nil {
		t.Fatal("no error")
	}
	if number != 3 {
		t.Fatalf("destination changed to %d", number)
	}
}

func TestIntBetweenBounds(t *testing.T) {
	for _, value := range []string{"0", "2147483647"} {
		t.Setenv(name, value)
		var number int
		if err := IntBetween(name, &number, 0, math.MaxInt32); err != nil {
			t.Fatalf("%s: %v", value, err)
		}
	}
}
