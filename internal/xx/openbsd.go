//go:build openbsd

package xx

import "golang.org/x/sys/unix"

func Unveil(path, flags string) error {
	return unix.Unveil(path, flags)
}

func UnveilBlock() error {
	return unix.UnveilBlock()
}

func PledgePromises(promises string) error {
	return unix.PledgePromises(promises)
}
