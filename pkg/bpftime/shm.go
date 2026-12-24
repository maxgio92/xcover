//go:build linux

package bpftime

const (
	// bpftime reads the shared memory name from this variable
	// (runtime/src/bpftime_config.cpp) into a 256-byte buffer.
	envGlobalShmName = "BPFTIME_GLOBAL_SHM_NAME"
	defaultShmName   = "bpftime_maps_shm"
)

// ShmName returns the name of the global shared memory segment bpftime uses:
// the value of BPFTIME_GLOBAL_SHM_NAME when lookupEnv finds it, the bpftime
// default otherwise.
func ShmName(lookupEnv func(string) (string, bool)) string {
	if name, ok := lookupEnv(envGlobalShmName); ok {
		return name
	}

	return defaultShmName
}
