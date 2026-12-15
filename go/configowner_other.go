//go:build !unix

package parallelworks

import "os"

// fileOwner reports no owner off Unix, where a file takes its ACL from its directory.
func fileOwner(os.FileInfo) (uid, gid uint32, links uint64, ok bool) { return 0, 0, 0, false }
