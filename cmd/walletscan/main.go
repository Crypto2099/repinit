// Command walletscan lists the tokens a Cardano wallet or policy holds, reads
// their metadata through Koios, and backs up the files that metadata points
// at. It is an unreleased support command over package wallet.
package main

import (
	"os"

	"github.com/crypto2099/repinit/internal/wallet"
)

func main() {
	os.Exit(wallet.Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
