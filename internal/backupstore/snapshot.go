package backupstore

import "github.com/moooyo/goby/internal/pinnedfs"

// Snapshot is a pinned immutable-size descriptor. Its context closes the file;
// HTTP code is separately responsible for deadlines on a blocked response body.
type Snapshot struct {
	*pinnedfs.Snapshot
}
