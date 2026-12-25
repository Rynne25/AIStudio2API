package main

func (d *autoDeployer) setEnabled(enabled bool) {
	d.mu.Lock()
	d.disabled.Store(!enabled)
	d.mu.Unlock()
}

func (d *autoDeployer) isEnabled() bool {
	return !d.disabled.Load()
}
