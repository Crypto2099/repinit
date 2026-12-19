// Command walletscan lists the tokens a Cardano wallet or policy holds, reads
// their metadata through Koios, and reports which files that metadata points
// at and in what form. With the backup subcommand it saves those files. It is
// an unreleased support command over package wallet; see there for its input
// and its environment variables.
package main

import (
	"os"

	"github.com/crypto2099/repinit/internal/wallet"
)

func main() {
	os.Exit(wallet.Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
