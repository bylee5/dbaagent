//go:build !unix

package vault

func ownLikeDir(string) error { return nil }
