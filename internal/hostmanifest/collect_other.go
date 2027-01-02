//go:build !linux

package hostmanifest

func collectPlatform(doc *Document, opts CollectOpts) {
	m := &doc.HostManifest
	m.CacheDirs = homeCacheDirs(opts.HomeDir)
	m.Tools = probeTools(opts.LookPath)
}
