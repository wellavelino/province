// Command province creates, lists, provisions and destroys throwaway Incus environments.
package main

import (
	"os"

	"github.com/wellavelino/province/internal/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:], os.Stdout, os.Stderr))
}
