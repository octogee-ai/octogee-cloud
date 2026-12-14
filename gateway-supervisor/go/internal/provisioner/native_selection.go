//go:build !kind_native_provisioner

package provisioner

// NativeRunner controls dispatch and transfer selection at build time only.
const NativeRunner = false
