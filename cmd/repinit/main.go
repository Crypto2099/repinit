// Command repinit backs up the files a user pinned with Blockfrost's IPFS
// service, or the files of the tokens in a wallet or under a policy, as
// verified CAR files on their own disk, before the service closes. It pins
// Blockfrost backups on Filebase, on Pinata, on the user's own IPFS node, or
// on several of these.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/crypto2099/repinit/internal/wallet"
	"github.com/crypto2099/repinit/internal/wizard"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	var (
		dir         = flag.String("dir", "", "backup folder (asked if not given)")
		kuboAddr    = flag.String("kubo", "", `IPFS node API address, or "none" (looked for and asked if not given)`)
		filebase    = flag.String("filebase", "", `"none" to skip pinning on Filebase (asked if not given)`)
		pinataOpt   = flag.String("pinata", "", `"none" to skip pinning on Pinata (asked if not given)`)
		gateways    = flag.String("gateways", "", `comma-separated trustless gateway URLs, or "none"`)
		concurrency = flag.Int("concurrency", 4, "how many files to work on at once")
		reverify    = flag.Bool("reverify", false, "re-check every existing backup and redo any that fail, and pin and check every file again where it is pinned")
		other       = flag.String("other", "", `wallet and policy backups: "none", "all", or a file of references (one per line, as others.csv lists them) to save besides the images, files and logos (asked if not given)`)
		noWait      = flag.Bool("no-wait", false, "do not wait for Enter before closing")
		showVersion = flag.Bool("version", false, "print the version and exit")
	)
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	// The token is never a flag, so "none" is the only value -filebase
	// takes. Anything else would otherwise be ignored without a word.
	if *filebase != "" && !strings.EqualFold(strings.TrimSpace(*filebase), "none") {
		fmt.Fprintln(os.Stderr, `-filebase takes only "none". The Filebase token is asked for, never given as an option.`)
		os.Exit(2)
	}
	if *pinataOpt != "" && !strings.EqualFold(strings.TrimSpace(*pinataOpt), "none") {
		fmt.Fprintln(os.Stderr, `-pinata takes only "none". The Pinata key is asked for, never given as an option.`)
		os.Exit(2)
	}

	if *other != "" {
		if _, err := wallet.OtherChoice(*other); err != nil {
			fmt.Fprintln(os.Stderr, "-other:", err)
			os.Exit(2)
		}
	}

	opt := wizard.Options{
		Dir:           *dir,
		Kubo:          *kuboAddr,
		Filebase:      *filebase,
		FilebaseURL:   os.Getenv("REPINIT_FILEBASE_URL"),
		Pinata:        *pinataOpt,
		PinataURL:     os.Getenv("REPINIT_PINATA_URL"),
		Concurrency:   *concurrency,
		Reverify:      *reverify,
		SetAsideAfter: 5,
		Version:       version,
		BlockfrostURL: os.Getenv("REPINIT_BLOCKFROST_URL"),
		KoiosURL:      os.Getenv("REPINIT_KOIOS_URL"),
		KoiosToken:    strings.TrimSpace(os.Getenv("REPINIT_KOIOS_TOKEN")),
		Router:        strings.TrimSpace(os.Getenv("REPINIT_ROUTER_URL")),
		Other:         strings.TrimSpace(*other),
	}
	switch g := strings.TrimSpace(*gateways); {
	case g == "":
	case strings.EqualFold(g, "none"):
		opt.Gateways = []string{}
	default:
		for _, s := range strings.Split(g, ",") {
			if s = strings.TrimSpace(s); s != "" {
				opt.Gateways = append(opt.Gateways, s)
			}
		}
	}

	u := wizard.NewUI(os.Stdin, os.Stdout)
	err := wizard.Run(context.Background(), u, opt)
	if err != nil {
		fmt.Fprintln(os.Stdout)
		fmt.Fprintln(os.Stdout, "The program stopped:", err)
	}
	// A console window opened by double-clicking on Windows closes as soon
	// as the program exits, taking the summary with it.
	if runtime.GOOS == "windows" && u.Interactive() && !*noWait {
		u.WaitEnter("Press Enter to close this window.")
	}
	if err != nil {
		os.Exit(1)
	}
}
