//go:build linux || windows

package fsmount

import (
	"testing"
	"testing/synctest"

	"github.com/Files-com/files-sdk-go/v3/fsmount/internal/log"
)

func TestOpenHandlesCloseStopsSweeperThatJustStarted(t *testing.T) {
	// synctest fails the test if the sweeper still runs when it ends.
	synctest.Test(t, func(t *testing.T) {
		NewOpenHandles(&log.NoOpLogger{}).Close()
	})
}
