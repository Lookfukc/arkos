//go:build !linux

package volume

import "os"

// syncData 在别的系统上就是普通的 Sync。
func syncData(f *os.File) error { return f.Sync() }

// keepSize 在别的系统上不做：照常写、照常落盘。
func keepSize(*os.File, int64) error { return errNoPrealloc }
