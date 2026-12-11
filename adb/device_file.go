package adb

import (
	"io"
)

// Stat gets file information from the device using sync service
func (d *Device) Stat(path string) (*SyncStatEntry, error) {
	syncService, err := d.NewSyncService()
	if err != nil {
		return nil, err
	}
	defer syncService.Close()

	return syncService.Stat(path)
}

// Readdir lists files in a directory on the device using sync service
func (d *Device) Readdir(path string) ([]string, error) {
	syncService, err := d.NewSyncService()
	if err != nil {
		return nil, err
	}
	defer syncService.Close()

	entries, err := syncService.Readdir(path)
	if err != nil {
		return nil, err
	}

	// Convert DirEntry to string list (names only)
	files := make([]string, 0, len(entries))
	for _, entry := range entries {
		files = append(files, entry.Name)
	}
	return files, nil
}

// Pull pulls a file from the device using sync service.
//
// The returned reader owns the sync connection: closing it also closes the
// underlying service connection.
func (d *Device) Pull(path string) (io.ReadCloser, error) {
	syncService, err := d.NewSyncService()
	if err != nil {
		return nil, err
	}

	reader, err := syncService.Pull(path)
	if err != nil {
		_ = syncService.Close()
		return nil, err
	}

	return &syncPullReader{ReadCloser: reader, syncService: syncService}, nil
}

// syncPullReader closes the sync service together with the pull stream so a
// completed or aborted pull does not leak a connection to the adb server.
type syncPullReader struct {
	io.ReadCloser
	syncService *SyncService
}

func (r *syncPullReader) Close() error {
	err := r.ReadCloser.Close()
	if closeErr := r.syncService.Close(); err == nil {
		err = closeErr
	}
	return err
}

// Push pushes a file to the device using sync service
func (d *Device) Push(reader io.Reader, path string, mode uint32) error {
	syncService, err := d.NewSyncService()
	if err != nil {
		return err
	}
	defer syncService.Close()

	opts := SyncPushOptions{
		Mode: mode,
	}
	return syncService.Push(reader, path, opts)
}

// ReadFile reads a file on the device and returns its content as a byte slice
func (d *Device) ReadFile(path string) ([]byte, error) {
	syncService, err := d.NewSyncService()
	if err != nil {
		return nil, err
	}
	defer syncService.Close()
	return syncService.ReadFile(path)
}
