//go:build !openbsd

package xx

func Unveil(path, flags string) error    { return nil }
func UnveilBlock() error                 { return nil }
func PledgePromises(promises string) error { return nil }
