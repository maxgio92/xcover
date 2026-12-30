//go:build linux && userspace && !cgo

package bpftime

// cgoLinked is false in a userspace build without cgo, where Go drops cgo.go.
const cgoLinked = false
