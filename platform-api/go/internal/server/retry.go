package server

import (
	"errors"
	"net/http"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// RetryLater returns the status and code for a change that was refused only for
// now, and sets Retry-After. It returns no code for any other error.
func RetryLater(w http.ResponseWriter, err error) (int, string) {
	switch {
	case errors.Is(err, platformstate.ErrUserMoving):
		// The median move takes two minutes.
		w.Header().Set("Retry-After", "120")
		return 409, "owner_moving"
	case platformstate.IsBusy(err):
		w.Header().Set("Retry-After", "5")
		return 503, "store_busy"
	}
	return 0, ""
}
