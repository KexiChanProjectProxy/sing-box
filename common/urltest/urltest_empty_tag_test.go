package urltest

import (
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
)

// A group that selects nothing resolves to the empty tag, which has no
// history.
func TestHistoryIgnoresEmptyTag(t *testing.T) {
	storage := NewHistoryStorage()
	storage.StoreURLTestHistory("", &adapter.URLTestHistory{Time: time.Now(), Delay: 10})
	if storage.LoadURLTestHistory("") != nil {
		t.Fatal("history stored under the empty tag")
	}
	storage.DeleteURLTestHistory("")
}
