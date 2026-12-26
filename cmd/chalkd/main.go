// Command chalkd is the chalkos node agent, the same program on every image.
package main

import "github.com/chalkos-dev/chalkos/pkg/chalkd/daemon"

func main() {
	daemon.Main()
}
