package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// invalidGracePeriodQueries are the queries that a code sandbox delete
// refuses, by what is wrong with them.
var invalidGracePeriodQueries = map[string]string{
	"an empty value":               "gracePeriodSeconds=",
	"no value":                     "gracePeriodSeconds",
	"the parameter two times":      "gracePeriodSeconds=5&gracePeriodSeconds=5",
	"a value above the maximum":    "gracePeriodSeconds=1801",
	"a value too large for a uint": "gracePeriodSeconds=99999999999999999999",
	"a negative value":             "gracePeriodSeconds=-1",
	"a plus sign":                  "gracePeriodSeconds=%2B5",
	"a space before the value":     "gracePeriodSeconds=+5",
	"a space after the value":      "gracePeriodSeconds=5%20",
	"a fraction":                   "gracePeriodSeconds=5.0",
	"an exponent":                  "gracePeriodSeconds=1e3",
	"a hexadecimal value":          "gracePeriodSeconds=0x10",
	"an underscore":                "gracePeriodSeconds=1_0",
	"a digit that is not ASCII":    "gracePeriodSeconds=%EF%BC%95",
	"a word":                       "gracePeriodSeconds=soon",
	"a query that cannot be read":  "gracePeriodSeconds=5;force=true",
	"an escape that is not valid":  "gracePeriodSeconds=%zz",
	"another letter case":          "graceperiodseconds=5",
	"a second parameter":           "gracePeriodSeconds=5&force=true",
	"only another parameter":       "force=true",
}

func parseGracePeriodOf(rawQuery string) (time.Duration, bool, *httptest.ResponseRecorder) {
	request := httptest.NewRequest(http.MethodDelete, "/code/sandbox-groups/abc", nil)
	request.URL.RawQuery = rawQuery
	recorder := httptest.NewRecorder()
	gracePeriod, ok := parseGracePeriodQuery(recorder, request)
	return gracePeriod, ok, recorder
}

func TestParseGracePeriodQueryReadsWholeSeconds(t *testing.T) {
	for rawQuery, want := range map[string]time.Duration{
		"":                        0,
		"gracePeriodSeconds=0":    0,
		"gracePeriodSeconds=1":    time.Second,
		"gracePeriodSeconds=007":  7 * time.Second,
		"gracePeriodSeconds=1800": maxCodeGracePeriod,
	} {
		gracePeriod, ok, recorder := parseGracePeriodOf(rawQuery)
		if !ok || gracePeriod != want {
			t.Errorf("query %q: got %s ok=%t body=%s, want %s", rawQuery, gracePeriod, ok, recorder.Body.String(), want)
		}
	}
}

// A query that is not valid must never read as a delete with no grace period.
func TestParseGracePeriodQueryRefusesInvalidQueries(t *testing.T) {
	for name, rawQuery := range invalidGracePeriodQueries {
		t.Run(name, func(t *testing.T) {
			gracePeriod, ok, recorder := parseGracePeriodOf(rawQuery)
			if ok || gracePeriod != 0 || recorder.Code != http.StatusBadRequest {
				t.Fatalf("query %q: got %s ok=%t status=%d, want a 400", rawQuery, gracePeriod, ok, recorder.Code)
			}
		})
	}
}

// The deadline is a whole second, and the time from now to the deadline is
// never less than the grace period.
func TestDrainDeadlineIsNeverBeforeTheEndOfTheGracePeriod(t *testing.T) {
	wholeSecond := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		now  time.Time
		want time.Time
	}{
		"now is a whole second":       {now: wholeSecond, want: wholeSecond.Add(time.Second)},
		"now is late in its second":   {now: wholeSecond.Add(950 * time.Millisecond), want: wholeSecond.Add(2 * time.Second)},
		"now is one nanosecond after": {now: wholeSecond.Add(time.Nanosecond), want: wholeSecond.Add(2 * time.Second)},
	} {
		if got := drainDeadline(tc.now, time.Second); got != tc.want.Unix() {
			t.Errorf("%s: deadline = %d, want %d", name, got, tc.want.Unix())
		}
	}
}
