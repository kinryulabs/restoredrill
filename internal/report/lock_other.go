//go:build !unix

package report

import "os"

func lock(*os.File) error { return nil }
