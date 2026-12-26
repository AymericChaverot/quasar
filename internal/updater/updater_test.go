package updater

import (
	"path/filepath"
	"testing"

	"quasar/internal/db"
	"quasar/internal/notify"
)

// Versions that come out one after the other leave one unread notification,
// about the latest.
func TestReleaseAlertReplacesTheUnreadOne(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	notify.Raise(database, releaseAlert("v9.0.0"))
	notify.Raise(database, releaseAlert("v9.0.1"))
	got, err := db.Notifications(database, 1, db.NotificationFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Title != "Quasar v9.0.1 is available" {
		t.Fatalf("the bell holds %+v", got)
	}
}
