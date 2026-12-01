//go:build !linux

package library

type localDirectoryWatcher struct{}

func (s *Store) startLocalDirectoryWatcher(_ LocalDirectoryWatcherOptions) (*localDirectoryWatcher, error) {
	return nil, nil
}

func (w *localDirectoryWatcher) requestRefresh() {}

func (w *localDirectoryWatcher) stop() {}
