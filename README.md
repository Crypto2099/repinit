# repinit

Back up everything you pinned with Blockfrost IPFS before the service closes.

Blockfrost's [shutdown announcement](https://blog.blockfrost.io/blockfrost-is-shutting-down/) says its IPFS service closes on **30 December 2026**. The announcement offers no export or migration for pins, and does not say whether pinned files can still be downloaded after that day. repinit lists every file you pinned with Blockfrost, saves a checked copy of each one on your computer, and tells you, file by file, which are safe and which are still at risk.

It is for anyone who pinned files through Blockfrost, such as a Cardano NFT project whose on-chain metadata points at `ipfs://` links. You do not need to know anything about IPFS to use it: download one file, open it, and answer the questions it asks.

## What this version does

- Lists every pin in your Blockfrost IPFS project, whatever its state.
- Saves the original blocks of each CID to a file on your computer and checks every block against its CID. Your content keeps the exact CIDs your metadata refers to.
- Writes a plain-language report: how many files were saved, and every file that was not, with the reason.

Your files also need a new home where marketplaces and wallets can load them, such as Filebase, Pinata, or an IPFS node that stays online. This version makes the backup but does not upload it anywhere. Moving the backup to a pinning service comes in a later version, which starts from the backup this one makes. Run this version before 30 December 2026.

## Before you start

- Your Blockfrost **IPFS project ID**. It starts with `ipfs` and is shown on your Blockfrost dashboard. A Cardano project ID, which starts with `mainnet`, `preprod` or `preview`, will not work. If you have more than one IPFS project, run the program once for each, with a different backup folder.
- Enough free disk space for your pinned files. The program adds up their size and tells you before it starts.
- An internet connection.

## Download

Get the file for your computer from the [latest release](https://github.com/crypto2099/repinit/releases/latest):

| Computer | File name ends with |
|---|---|
| Windows | `-windows.exe` |
| Mac with an Apple chip (M1 or later) | `-mac-apple-chip.zip` |
| Mac with an Intel processor | `-mac-intel.zip` |
| Linux on a 64-bit PC | `-linux-x64.tar.gz` |
| Linux on 64-bit ARM, such as a Raspberry Pi 4 or 5 | `-linux-arm64.tar.gz` |

To check which Mac you have, open the Apple menu and choose About This Mac. If it lists a **Chip** such as Apple M1, use the Apple chip file. If it lists a **Processor** made by Intel, use the Intel file.

The program is not signed with an Apple or Microsoft developer certificate, so your computer warns you the first time you open it. The steps below get past that warning.

### Windows

1. Download the `.exe` file. If your browser warns that the file is not commonly downloaded, choose to keep it.
2. Double-click the file in your Downloads folder.
3. If a blue window says **Windows protected your PC**, click **More info**, then **Run anyway**.
4. A black window opens and the program starts asking questions. When it has finished, it waits for you to press Enter before the window closes.

If Windows says Smart App Control blocked the program, there is no way to allow only this program. Smart App Control can be turned off in the Windows Security app. Before you turn it off, read Microsoft's [Smart App Control questions](https://support.microsoft.com/en-us/topic/what-is-smart-app-control-285ea03d-fa88-4d56-882e-6698afdb7003), which explain when it can be turned back on.

### Mac

1. Download the `.zip` file and double-click it in your Downloads folder. This makes a folder whose name starts with `repinit`.
2. Open that folder and double-click `repinit`.
3. macOS says it cannot open the program, or that Apple cannot check it for malicious software. Click **Done**.
4. Open the Apple menu, choose **System Settings**, then **Privacy & Security**. Scroll down to the Security section, which mentions repinit, and click **Open Anyway**. The button stays there for about an hour after step 3.
5. Enter your login password and click **OK**. If macOS asks again whether to open repinit, click **Open**.
6. A Terminal window opens and the program starts asking questions.

Steps 3 to 5 are needed only the first time.

If no Open Anyway button appears, open the Terminal app, type `xattr -d com.apple.quarantine ` (with a space at the end), drag the `repinit` file from Finder into the Terminal window, and press Enter. Then double-click `repinit` again.

### Linux

```
tar -xzf repinit-*-linux-x64.tar.gz
./repinit-*/repinit
```

For the ARM file, use `repinit-*-linux-arm64.tar.gz` in the first command.

## What the program asks

1. **Where to keep the backup.** Press Enter to use the folder shown, called `blockfrost-ipfs-backup`, in your Documents folder or your home folder. Or type a different one. The prompt reads `Folder`.
2. **Your Blockfrost IPFS project ID.** The prompt reads `Project ID`. Paste it and press Enter. Nothing appears on screen while you type or paste. The ID is used only while the program runs and is never saved.
3. **Your own IPFS node (optional).** If you run IPFS Desktop or another IPFS node (Kubo), the program can ask it to find your files too. The prompt reads `Use an IPFS node?`. Say no if you are not sure. If you say yes, it also asks for `Node API address`. Press Enter to use the address shown, which is the usual one for IPFS Desktop.
4. **Backing up.** The program shows each file as it is saved, which can take a while. You can close the window at any time: open the program again, choose the same folder, and it continues where it stopped.

At the end it shows a summary and saves the full report in the backup folder.

## What you end up with

The backup folder holds:

- `cars/`: one `.car` file for each CID, holding the original blocks of that file.
- `report.txt`: the report. Files that were pinned at Blockfrost but could not be saved are listed first, because those are at risk.
- `manifest.json`: the program's record of progress.
- `repinit.log`: a log of each run.

**Keep this folder.** It is your copy of last resort. Make a second copy somewhere else, such as an external drive.

Each `.car` file is a standard CAR (version 1) file with the CID as its root, so any IPFS tool that imports CAR files can use it. On a Kubo node, for example, `ipfs dag import --pin-roots <file>` loads one and pins it.

## How it keeps your files safe

- It only reads from Blockfrost: it lists your pins and downloads files. It never deletes, unpins or changes anything there.
- Every block is checked against its CID before it is saved, and a file is kept only when all of its blocks are present.
- It never deletes a backup it has made.
- Your project ID is never written to disk: not to the backup folder, the log or the report.

For each CID, the program tries public IPFS gateways first, then your own IPFS node if you gave one. If neither has the file, it downloads the file from Blockfrost and rebuilds the blocks, and keeps the result only if it produces the original CID.

## Running it again

Running the program again with the same folder skips everything already saved and tries the rest. If Blockfrost's daily request limit is reached, the program stops and tells you when you can continue.

For repeat runs and support, these options can be given on the command line:

| Option | What it does |
|---|---|
| `-dir FOLDER` | Uses this backup folder without asking. |
| `-kubo ADDRESS` | Uses this IPFS node without asking, or `none` for no node. |
| `-gateways URL,URL` | Uses these gateways instead of the built-in list, or `none` for no gateways. |
| `-concurrency N` | Works on N files at once (default 4). |
| `-reverify` | Checks every existing backup again and redoes any that fail. |
| `-no-wait` | On Windows, closes without waiting for Enter. |
| `-version` | Prints the version. |

## Checking the download

Each release includes `SHA256SUMS.txt`, with a checksum for every file. To check a download, compute its checksum and compare it with the line for that file:

- Windows (PowerShell): `Get-FileHash repinit-0.1.0-windows.exe`
- Mac: `shasum -a 256 repinit-0.1.0-mac-apple-chip.zip`
- Linux: `sha256sum -c SHA256SUMS.txt --ignore-missing`

## Problems

Open an issue at [github.com/crypto2099/repinit/issues](https://github.com/crypto2099/repinit/issues), and attach `report.txt` and `repinit.log` from the backup folder. They list your CIDs but never contain your project ID.

## Building from source

With Go 1.27.1 or later:

```
go build ./cmd/repinit
go test ./...
```

`scripts/release.sh VERSION` builds the release files from a commit tagged `vVERSION`.

## License

Apache License 2.0; see [LICENSE](LICENSE). The release files include the licenses of the software built into the program, in `THIRD_PARTY_LICENSES.txt`.
