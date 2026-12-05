# repinit

Back up everything you pinned with Blockfrost IPFS before the service closes.

Blockfrost's [shutdown announcement](https://blog.blockfrost.io/blockfrost-is-shutting-down/) says its IPFS service closes on **30 December 2026**. The announcement offers no export or migration for pins, and does not say whether pinned files can still be downloaded after that day. repinit lists every file you pinned with Blockfrost, saves a checked copy of each one on your computer, pins the copies with Filebase or on your own IPFS node if you want, and tells you, file by file, which are safe and which are still at risk.

It is for anyone who pinned files through Blockfrost, such as a Cardano NFT project whose on-chain metadata points at `ipfs://` links. You do not need to know anything about IPFS to use it: download one file, open it, and answer the questions it asks.

## What this version does

- Lists every pin in your Blockfrost IPFS project, whatever its state.
- Saves the original blocks of each CID to a file on your computer and checks every block against its CID. Your content keeps the exact CIDs your metadata refers to.
- If you run your own IPFS node (Kubo, or IPFS Desktop, which runs Kubo), pins every saved file on it, then reads each one back from the node and checks it.
- If you give it a token for a Filebase bucket, pins every saved file there, then reads each one back from Filebase and checks it.
- Writes a plain-language report: how many files were saved and pinned, and every file that was not, with the reason.

Your files also need a home where marketplaces and wallets can load them. A node of your own keeps them, but serves them only while it is running and can be reached from the internet. Filebase, a pinning service that Blockfrost recommends for IPFS, keeps them on its own servers even when your computer is off. Its free plan holds up to 500 files and 5 GB. Run the program before 30 December 2026. Once the backup is made, pinning can be done at any time from the backup folder.

## Before you start

- Your Blockfrost **IPFS project ID**. It starts with `ipfs` and is shown on your Blockfrost dashboard. A Cardano project ID, which starts with `mainnet`, `preprod` or `preview`, will not work. If you have more than one IPFS project, run the program once for each, with a different backup folder.
- Enough free disk space for your pinned files. The program adds up their size and tells you before it starts.
- An internet connection.
- If you want your files pinned on Filebase, a Filebase account. Signing up is free, and the program shows how to get the token it needs.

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

The Mac and Windows versions are signed. The Mac version is signed with a Developer ID certificate and notarized by Apple. The Windows version is signed through Microsoft's Artifact Signing, with Adam Dean as the publisher. Windows can still warn about a new program until enough people have downloaded it, and the Windows steps below get past that warning.

### Windows

1. Download the `.exe` file. If your browser warns that the file is not commonly downloaded, choose to keep it.
2. Double-click the file in your Downloads folder.
3. If a blue window says **Windows protected your PC**, click **More info**. Check that the publisher is Adam Dean, then click **Run anyway**.
4. A black window opens and the program starts asking questions. When it has finished, it waits for you to press Enter before the window closes.

Because the file is signed, Smart App Control, which blocks unsigned programs, should let it run on computers where it is turned on.

### Mac

1. Download the `.zip` file and double-click it in your Downloads folder. This makes a folder whose name starts with `repinit`.
2. Open that folder and double-click `repinit`.
3. The first time, macOS asks whether you are sure you want to open it, because it was downloaded from the internet. Click **Open**. Your Mac checks the program with Apple at this point, so it needs to be online.
4. A Terminal window opens and the program starts asking questions.

If macOS says it cannot open repinit instead, click **Done**. Then open the Apple menu, choose **System Settings**, then **Privacy & Security**, scroll down to the Security section, click **Open Anyway**, and enter your login password.

### Linux

```
tar -xzf repinit-*-linux-x64.tar.gz
./repinit-*/repinit
```

For the ARM file, use `repinit-*-linux-arm64.tar.gz` in the first command.

## What the program asks

1. **Where to keep the backup.** Press Enter to use the folder shown, called `blockfrost-ipfs-backup`, in your Documents folder or your home folder. Or type a different one. The prompt reads `Folder`.
2. **Your Blockfrost IPFS project ID.** The prompt reads `Project ID`. Paste it and press Enter. Nothing appears on screen while you type or paste. Anything that does not start with `ipfs`, such as a Cardano project ID, is refused and not sent anywhere. The ID is used only while the program runs and is never saved. If the folder already holds a list of your pins from an earlier run, you can press Enter without typing anything to use that list instead.
3. **Your own IPFS node (optional).** If you run IPFS Desktop or another IPFS node (Kubo), the program can ask it to find files the public gateways cannot, and can pin your files on it in step 5. When a node is running on the same computer, the program finds it and asks `Use it?`. Otherwise it asks `Use an IPFS node on another machine?`; say no if you are not sure. If you say yes, it asks for `Node API address`, such as `192.168.1.20:5001`.
4. **Backing up.** The program shows each file as it is saved, which can take a while. You can close the window at any time: open the program again, choose the same folder, and it continues where it stopped.
5. **Pinning on your IPFS node.** If you chose a node, the program asks `Pin N backed-up files on this node?`. Press Enter to pin them. Each file goes to the node from the backup folder, so nothing is downloaded again. If you have no node, this step says what running one involves (see [Running your own IPFS node](#running-your-own-ipfs-node)). It also says where to get IPFS Desktop, which runs a node as an app, or Kubo, the same node run from a terminal. Then it asks `Look for an IPFS node on this computer?`. To use a node, install and start it, then type `y` and press Enter: the program finds the node and pins your files on it. Press Enter on its own to go on without one.
6. **Pinning on Filebase (optional).** The program asks `Pin your backups on Filebase?`. Type `y` and press Enter to pin them in a Filebase bucket. It then shows how to get a token: sign in at [console.filebase.com](https://console.filebase.com), create an IPFS bucket under **Buckets** if you have none, open **Access Keys**, and under **IPFS RPC API endpoint** choose the bucket, generate a token and copy its **Secret Access Token**. Paste it at the `Filebase token` prompt. Nothing appears on screen while you paste, and the token is used only while the program runs and is never saved. If your files go past the free plan's 500 files or 5 GB, the program says so and asks `Pin anyway?`. On the free plan, Filebase refuses the files past that limit, and the report lists them as not pinned.

At the end it shows a summary and saves the full report in the backup folder.

## What you end up with

The backup folder holds:

- `cars/`: one `.car` file for each CID, holding the original blocks of that file.
- `report.txt`: the report. Files that were pinned at Blockfrost but could not be saved are listed first, because those are at risk. If you pinned the files on a node or on Filebase, the report also says how many are pinned there and lists any that could not be.
- `manifest.json`: the program's record of progress.
- `repinit.log`: a log of each run.

**Keep this folder.** It is your copy of last resort. Make a second copy somewhere else, such as an external drive.

Each `.car` file is a standard CAR (version 1) file with the CID as its root, so any IPFS tool that imports CAR files can use it. On a Kubo node, for example, `ipfs dag import --pin-roots <file>` loads one and pins it.

## How it keeps your files safe

- It only reads from Blockfrost: it lists your pins and downloads files. It never deletes, unpins or changes anything there.
- Every block is checked against its CID before it is saved, and a file is kept only when all of its blocks are present.
- It never deletes a backup it has made.
- A file counts as pinned on your node only after the program has read it back from the node, using only the blocks the node already holds, and checked every block. On Filebase, a file counts as pinned only after Filebase lists it as pinned in your bucket and the program has read back every block from Filebase and checked it.
- Your project ID is never written to disk: not to the backup folder, the log or the report. Neither is your Filebase token nor your node's API password, if it has one.

For each CID, the program tries public IPFS gateways first, then your own IPFS node if you gave one. If neither has the file, it downloads the file from Blockfrost and rebuilds the blocks, and keeps the result only if it produces the original CID.

## Running your own IPFS node

An IPFS node on your own computer keeps your files on IPFS, and the program pins your backups on it in step 5.

**It serves your files only while it runs.** Marketplaces and wallets can load your files from it only while the computer is switched on, connected to the internet, and running IPFS Desktop or Kubo. On Mac and Windows, IPFS Desktop can be set to start when the computer starts. To keep your files visible while your computer is off, also pin them on Filebase.

**It uses your internet connection the whole time it runs.** A node stays connected to other IPFS nodes even when nobody is loading your files, and when other nodes can reach it from the internet, it also answers their requests to find content. If your internet plan has a data cap, keep an eye on it. Kubo has no setting that caps its bandwidth, but two settings lower it:

- `Routing.Type` set to `autoclient`: the node no longer answers other nodes' requests to find content.
- `Provide.Strategy` set to `pinned`: the node announces only the files you pinned, not everything it has fetched.

In IPFS Desktop, change these on the Settings screen. With Kubo, run for example `ipfs config Routing.Type autoclient`. Restart the node afterward.

**Keep its controls private.** Besides the connection other IPFS nodes use, a node has two web interfaces. Its API, on port 5001, gives full control of the node. Its gateway, on port 8080, fetches and serves any file anyone asks it for. Out of the box, both answer only on the computer the node runs on. Do not forward either port on your router or open it in a firewall. Anyone who can reach the API can take over the node, and anyone who can reach the gateway can make it download and serve other people's files, filling your disk and using your bandwidth. Kubo's documentation says: "NEVER EXPOSE UNPROTECTED ADMIN RPC TO LAN OR THE PUBLIC INTERNET". To let the program use a node on another computer in your home, first give that node's API a secret with Kubo's `API.Authorizations` setting, and type the secret when the program asks for a password.

**Limit what it stores.** Besides the files you pin, a node keeps a copy of everything it fetches, such as files opened through it, until garbage collection removes them. Garbage collection never removes pinned files. IPFS Desktop turns it on. Kubo leaves it off unless you start the node with `ipfs daemon --enable-gc`. It runs when the node's storage reaches 90% of `Datastore.StorageMax`, which is 10 GB unless you change it. That is a target, not a hard limit, so keep more free space on the disk than that.

Kubo's [configuration reference](https://github.com/ipfs/kubo/blob/master/docs/config.md) describes every setting, and [Using garbage collection in Kubo](https://docs.ipfs.tech/how-to/kubo-garbage-collection/) explains garbage collection.

## Running it again

Running the program again with the same folder skips everything already saved and tries the rest. Before pinning, it checks that the files an earlier run pinned on your node or on Filebase are still there, and pins any that are not. If Blockfrost's daily request limit is reached, the program stops and tells you when you can continue.

Pressing Enter at the `Project ID` prompt uses the list of pins saved by an earlier run. This still works after Blockfrost closes, so a finished backup can be pinned on a node or on Filebase at any time.

For repeat runs and support, these options can be given on the command line:

| Option | What it does |
|---|---|
| `-dir FOLDER` | Uses this backup folder without asking. |
| `-kubo ADDRESS` | Uses this IPFS node without asking, or `none` for no node. |
| `-filebase none` | Skips the Filebase step without asking. |
| `-gateways URL,URL` | Uses these gateways instead of the built-in list, or `none` for no gateways. |
| `-concurrency N` | Works on N files at once (default 4). |
| `-reverify` | Checks every existing backup again and redoes any that fail, then pins and checks every file again on your node and on Filebase, if you use them. |
| `-no-wait` | On Windows, closes without waiting for Enter. |
| `-version` | Prints the version. |

## Checking the download

Each release includes `SHA256SUMS.txt`, with a checksum for every file. To check a download, compute its checksum and compare it with the line for that file:

- Windows (PowerShell): `Get-FileHash repinit-*-windows.exe`
- Mac: `shasum -a 256 repinit-*-mac-*.zip`
- Linux: `sha256sum -c SHA256SUMS.txt --ignore-missing`

## Problems

Open an issue at [github.com/crypto2099/repinit/issues](https://github.com/crypto2099/repinit/issues), and attach `report.txt` and `repinit.log` from the backup folder. They list your CIDs but never contain your project ID or Filebase token.

## Building from source

With Go 1.27.1 or later:

```
go build ./cmd/repinit
go test ./...
```

`scripts/release.sh VERSION` builds the release files from a commit tagged `vVERSION`.

## License

Apache License 2.0; see [LICENSE](LICENSE). The release files include the licenses of the software built into the program, in `THIRD_PARTY_LICENSES.txt`.
