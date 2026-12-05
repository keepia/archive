package oauth

// SetWaitingHook makes f run when a caller of r finds an account's
// refresh lock taken, before it waits.
func SetWaitingHook(r *Refresher, f func()) { r.waiting = f }
