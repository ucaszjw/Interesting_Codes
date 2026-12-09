//go:build !windows

package main

// healNapCat is a no-op outside Windows: the Docker/NapCat pair runs on the
// Windows host, so there is nothing local to restart.
func (b *bot) healNapCat() {}
