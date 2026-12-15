//go:build !linux

package lifecycle

import "net"

// Recovery requires Linux flock and refused-listener proof. Other platforms
// retain the previous behavior and never remove an existing pathname.
func listenControlSocket(path string) (net.Listener, error) { return net.Listen("unix", path) }
