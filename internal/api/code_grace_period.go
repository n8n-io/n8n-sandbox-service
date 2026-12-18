// This file reads the grace period of a code sandbox delete, and gives the
// drain deadline that it sets.

package api

import (
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// maxCodeGracePeriod is the longest grace period of a code sandbox delete. A
// drain with the longest task timeout and the default output expiry ends
// after about 24 minutes: 2 minutes of upload, 15 minutes of task, 5 seconds
// of cancel grace, 5 minutes until the outputs expire and 2 minutes for one
// download.
const maxCodeGracePeriod = 30 * time.Minute

// gracePeriodParam is the only query parameter of a code sandbox delete.
const gracePeriodParam = "gracePeriodSeconds"

// parseGracePeriodQuery reads the optional gracePeriodSeconds query
// parameter. Without it, the grace period is 0. It answers 400 for any other
// query. Then ok is false.
func parseGracePeriodQuery(writer http.ResponseWriter, request *http.Request) (gracePeriod time.Duration, ok bool) {
	// URL.Query would drop a malformed parameter. The request would then
	// delete with no grace period, which stops the tasks.
	query, err := url.ParseQuery(request.URL.RawQuery)
	if err != nil {
		writeError(writer, http.StatusBadRequest, "malformed query string")
		return 0, false
	}
	for param := range query {
		if param != gracePeriodParam {
			writeError(writer, http.StatusBadRequest, "the only query parameter is gracePeriodSeconds")
			return 0, false
		}
	}
	values := query[gracePeriodParam]
	switch {
	case len(values) == 0:
		return 0, true
	case len(values) > 1:
		writeError(writer, http.StatusBadRequest, "gracePeriodSeconds may be given once")
		return 0, false
	}
	gracePeriod, valid := gracePeriodOf(values[0])
	if !valid {
		writeError(writer, http.StatusBadRequest, "invalid gracePeriodSeconds: a whole number from 0 to 1800")
		return 0, false
	}
	return gracePeriod, true
}

// gracePeriodOf returns the grace period that seconds gives. valid is false
// unless seconds has decimal digits only and is at most maxCodeGracePeriod.
func gracePeriodOf(seconds string) (gracePeriod time.Duration, valid bool) {
	// ParseUint takes no sign, no space and no fraction.
	count, err := strconv.ParseUint(seconds, 10, 32)
	if err != nil || count > uint64(maxCodeGracePeriod/time.Second) {
		return 0, false
	}
	return time.Duration(count) * time.Second, true
}

// drainDeadline returns the drain deadline, in Unix seconds, of a sandbox
// that becomes draining at now with gracePeriod. It rounds now up to a whole
// second, so the deadline is never before the end of the grace period.
func drainDeadline(now time.Time, gracePeriod time.Duration) int64 {
	return unixSecondsRoundedUp(now) + idleSeconds(gracePeriod)
}

// unixSecondsRoundedUp returns the first whole Unix second that is not before
// moment.
func unixSecondsRoundedUp(moment time.Time) int64 {
	seconds := moment.Unix()
	if moment.Nanosecond() != 0 {
		seconds++
	}
	return seconds
}
