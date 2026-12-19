# repinit

Back up everything you pinned with Blockfrost IPFS, and the files of the tokens in a wallet or under a policy, before the service closes.

Blockfrost's [shutdown announcement](https://blog.blockfrost.io/blockfrost-is-shutting-down/) says its IPFS service closes on **30 December 2026**. The announcement offers no export or migration for pins, and does not say whether pinned files can still be downloaded after that day. repinit does two things. It lists every file you pinned with Blockfrost, saves a checked copy of each one on your computer, and pins the copies with Filebase, Pinata or on your own IPFS node if you want. It tells you, file by file, which are safe and which are still at risk. And, if you give it a wallet's address or a policy ID, it finds the images and other files that the wallet's tokens (or every token of the policy) point at on IPFS, and saves a checked copy of each one, named after its token.

The second part is for people who do not know whether a project they own, or tokens they hold, used Blockfrost for pinning. It does not need a Blockfrost account. If a token's files were pinned only at Blockfrost, whether its image stays online after 30 December depends on who else keeps a copy.

It is for anyone with files on IPFS through Blockfrost, such as a Cardano NFT project whose on-chain metadata points at `ipfs://` links, or a collector who wants their own copy of their tokens' media. You do not need to know anything about IPFS to use it: download one file, open it, and answer the questions it asks.

## What this version does

The program first asks what you want to back up: your Blockfrost pins, the tokens of a wallet, or the tokens of a policy.

For your Blockfrost pins:

- Lists every pin in your Blockfrost IPFS project, whatever its state.
- Saves the original blocks of each CID to a file on your computer and checks every block against its CID. Your content keeps the exact CIDs your metadata refers to.
- If you run your own IPFS node (Kubo, or IPFS Desktop, which runs Kubo), pins every saved file on it, then reads each one back from the node and checks it.
- If you give it a token for a Filebase bucket, pins every saved file there, then reads each one back from Filebase and checks it.
- If you give it a key for a Pinata account, uploads every saved file that Pinata can take, then reads each one back from Pinata and checks that it kept its CID.
- Writes a plain-language report: how many files were saved and pinned, and every file that was not, with the reason.

For a wallet or a policy:

- Reads the list of tokens from Koios, a public service, together with each token's metadata.
- Finds the IPFS files the metadata points at (images, other files, logos, and the like), checks which of them can still be found on the IPFS network, and saves a checked copy of each one on your computer.
- Writes the files out under names that say which token they belong to, with a spreadsheet listing every token and file, and a plain-language report of what was saved and what could not be found.
- Does not pin these files anywhere. The saved copies are your backup; a later version of this program can pin them on a service for you.

Your files also need a home where marketplaces and wallets can load them. A node of your own keeps them, but serves them only while it is running and can be reached from the internet. Filebase, a pinning service that Blockfrost recommends for IPFS, and Pinata keep them on their own servers even when your computer is off. Filebase's free plan holds up to 500 files and 5 GB; Pinata's holds up to 500 files and 1 GB. Run the program before 30 December 2026. Once a Blockfrost backup is made, pinning can be done at any time from the backup folder.

## Before you start

- For your Blockfrost pins: your Blockfrost **IPFS project ID**. It starts with `ipfs` and is shown on your Blockfrost dashboard. A Cardano project ID, which starts with `mainnet`, `preprod` or `preview`, will not work. If you have more than one IPFS project, run the program once for each, with a different backup folder.
- For a wallet: the wallet's address, which starts with `addr1` or `stake1`. An address is public. You never need a recovery phrase or any key, and the program refuses one if you paste it. Only Cardano mainnet addresses work.
- For a policy: the policy ID, 56 letters and digits.
- Enough free disk space. For Blockfrost pins the program adds up their size and tells you before it starts. A wallet or a policy can hold tens of gigabytes of files, and the program says how much room it needs before it saves them.
- An internet connection.
- If you want your Blockfrost files pinned on Filebase, a Filebase account. Signing up is free, and the program shows how to get the token it needs.
- If you want them pinned on Pinata, a Pinata account. Signing up is free, and the program shows how to make the key it needs: a key with only Files (read and write) and Gateways (read) switched on, not an Admin key. Your account also needs a dedicated gateway, which Pinata creates under Gateways.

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

The first question is what you want to back up: `Choose 1, 2 or 3`. Press Enter for 1.

1. The files you pinned with Blockfrost IPFS.
2. The files of the tokens in a wallet.
3. The files of every token of a policy.

If you point the program at a folder that already holds a backup (with `-dir`, or by choosing it at the folder question), it continues that backup and says which kind it found. A folder holds one kind of backup, for one Blockfrost project, one wallet or one policy. If you choose a folder that holds another, the program says so and asks for a different folder.

### Backing up your Blockfrost pins

1. **Where to keep the backup.** Press Enter to use the folder shown, called `blockfrost-ipfs-backup`, in your Documents folder or your home folder. Or type a different one. The prompt reads `Folder`. Do not use a folder that OneDrive or iCloud Drive uploads: a backup can be many gigabytes, and the program warns you if the folder is inside one.
2. **Your Blockfrost IPFS project ID.** The prompt reads `Project ID`. Paste it and press Enter. Nothing appears on screen while you type or paste. Anything that does not start with `ipfs`, such as a Cardano project ID, is refused and not sent anywhere. The ID is used only while the program runs and is never saved. If the folder already holds a list of your pins from an earlier run, you can press Enter without typing anything to use that list instead.
3. **Your own IPFS node (optional).** If you run IPFS Desktop or another IPFS node (Kubo), the program can ask it to find files the public gateways cannot, and can pin your files on it in step 5. When a node is running on the same computer, the program finds it and asks `Use it?`. Otherwise it asks `Use an IPFS node on another machine?`; say no if you are not sure. If you say yes, it asks for `Node API address`, such as `192.168.1.20:5001`.
4. **Backing up.** The program shows each file as it is saved, which can take a while. You can close the window at any time: open the program again, choose the same folder, and it continues where it stopped. The public gateways limit how fast they answer; when one asks the program to slow down, it says so, and files a gateway refused for that reason are asked for again at the end.
5. **Pinning on your IPFS node.** If you chose a node, the program asks `Pin N backed-up files on this node?`. Press Enter to pin them. Each file goes to the node from the backup folder, so nothing is downloaded again. If you have no node, this step says what running one involves (see [Running your own IPFS node](#running-your-own-ipfs-node)). It also says where to get IPFS Desktop, which runs a node as an app, or Kubo, the same node run from a terminal. Then it asks `Look for an IPFS node on this computer?`. To use a node, install and start it, then type `y` and press Enter: the program finds the node and pins your files on it. Press Enter on its own to go on without one.
6. **Pinning on Filebase (optional).** The program asks `Pin your backups on Filebase?`. Type `y` and press Enter to pin them in a Filebase bucket. It then shows how to get a token: sign in at [console.filebase.com](https://console.filebase.com), create an IPFS bucket under **Buckets** if you have none, open **Access Keys**, and under **IPFS RPC API endpoint** choose the bucket, generate a token and copy its **Secret Access Token**. Paste it at the `Filebase token` prompt. Nothing appears on screen while you paste, and the token is used only while the program runs and is never saved. If your files go past the free plan's 500 files or 5 GB, the program says so and asks `Pin anyway?`. On the free plan, Filebase refuses the files past that limit, and the report lists them as not pinned.
7. **Pinning on Pinata (optional).** The program asks `Pin your backups on Pinata?`. Type `y` and press Enter to continue. It asks whether your account is on the free plan, then shows how to make a key: sign in at [pinata.cloud](https://app.pinata.cloud), open **API Keys**, choose **New Key**, leave **Admin** off, and give the key only **Files: read and write** and **Gateways: read**. Pinata shows three values once, an API key, an API secret and a JWT. Copy the JWT, the longest of the three, and paste it at the `Pinata JWT` prompt. Nothing appears on screen while you paste, and the JWT is used only while the program runs and is never saved. If you paste the lines Pinata's copy-all button gives, the program uses the one that starts with `JWT` and ignores the others. The program then shows what it can send and what it cannot, how long it will take, and what the check will use of your plan's monthly gateway bandwidth and requests.

Before step 6, if any of your files or folders are over 100 MB, the program lists them and asks whether to pin them on the hosted services too. The recommendation is no: content this large fills a free plan quickly, and every time someone loads it, it counts against the plan's monthly traffic. A file you leave out stays in the backup folder, and the report lists it. Pinata takes a file over 100 MB only through an upload this version does not have, so a large file you choose to pin goes to Filebase.

What Pinata takes, and what it does not:

- Pinata's free plan holds 500 files and 1 GB. The program counts what your account holds now and sends only what fits, files that Blockfrost lists as pinned first. The report lists the rest as not sent, and says that a paid plan would hold them.
- Each file is uploaded in a way that keeps its original CID, and the upload is accepted only if Pinata answers with that CID. An upload that comes back with another CID is deleted from your Pinata account and recorded as failed. This is the only thing the program ever deletes anywhere.
- Folders, and files made with settings Pinata's upload does not offer, are not sent, because Pinata would give them a different CID. The report lists them. Pinata's free plan does not pin by CID, so they cannot be pinned there. Filebase takes the saved files as they are, so if you chose it too, it pins them.
- A file counts as pinned only after your Pinata account lists it and the program has read it back through your Pinata gateway and checked it against the CID. HTML files are pinned, but Pinata's gateway refuses to serve them from a `mypinata.cloud` address, so they cannot be read back and are not counted as pinned.
- Reading each file back uses some of your plan's monthly gateway bandwidth and requests. The program tells you how much before it sends anything, and, on a paid plan, asks you to type `yes` before it goes past what the plan includes.

At the end it shows a summary and saves the full report in the backup folder.

### Backing up the files of a wallet or a policy

This mode reads only public information, never needs a recovery phrase or any key, signs nothing and moves nothing.

1. **Where to keep the backup.** The default folders are `repinit-wallet-backup` and `repinit-policy-backup`. Use one folder for each wallet or policy. Keep the folder out of OneDrive and iCloud Drive: the backup can be tens of gigabytes, and the upload would fill your storage there.
2. **The wallet or the policy.** The prompt reads `Address or policy ID`. Paste an address (it starts with `addr1` or `stake1`) or a policy ID. Nothing shows while you paste, and the program shows what it understood once it has checked it: this keeps a recovery phrase pasted by mistake off your screen. A recovery phrase, a private key, a Blockfrost, Filebase or Pinata secret, or anything else that is not an address or a policy ID is refused and not sent anywhere. If you paste an address that has a stake part, the program reads the whole wallet, every address that shares that stake key, through its stake address. If the address has none (an enterprise address), it reads that one address. Before anything is sent, the program says what goes where and asks `Go ahead?`; it waits for a `y` or an `n`, so the Enter that ends a paste cannot answer it. If the folder already holds a backup, the program offers to scan the wallet again to pick up tokens added or removed since, and the answer is no unless you say yes.
3. **Reading the tokens.** The program asks Koios for the wallet's tokens and their metadata. This takes a few minutes for a large wallet. It then prints a summary: how many tokens, how many point at files on IPFS and how many distinct files that is, how many keep a file on the blockchain itself (saved too), on the web or on Arweave (listed, not saved), and how many have no metadata. The full list goes to `scan.txt` in the folder.
4. **Your own IPFS node (optional).** If you run a node, the program can ask it for files the public gateways cannot find. Any file the node finds stays pinned on the node and takes as much space there as the file itself. The program unpins and deletes nothing on your node. The node also tells the IPFS network that it has these files, which shows the node's address to anyone who asks for one. If you have no node and give `-gateways none`, there is nowhere to look and the program stops after the scan.
5. **Finding the files.** For each file, the program asks a public routing service which IPFS nodes announce it and fetches its first block from a public gateway, which tells it what the file is and how big. A file counts as not found only after every gateway has been asked. If a gateway refused for coming too soon or could not be reached, the file is listed as not answered yet, and a later run asks again. The gateways answer about 40 requests a minute, so a large wallet takes hours: the program tells you the estimate before it starts. You can close the window at any time and run the program again with the same folder to continue.
6. **What to save.** Two questions, both defaulting to no. The first covers files and folders over 100 MB: the program lists the largest and recommends leaving them out. The second covers references outside the token's image, files and logo, such as downloads, print files and source files; `others.csv` lists every one, and if some are over 100 MB the program asks about those separately. The program also checks that the disk has room, and asks `Start anyway?` if it does not. On a drive formatted as FAT32, content over 4 GB cannot be written, so it is left out and the report says why; NTFS and exFAT drives have no such limit.
7. **Saving the files.** The program fetches each file from a gateway, or from your node, checks every block against its CID and saves it, then writes each file out under a name that says which token it belongs to. Files that can run script when you open them in a browser (HTML and SVG files) are marked in `index.csv`, and the program warns you at the end. JavaScript files are saved with the ending `.js.txt` so they do not run by accident.

At the end it shows a report on screen: how many tokens have all their files saved, some, or none, and how many files were not found, not answered or left out. The full `report.txt` starts with a section, `WHAT YOU CAN DO`, that says what to do about each kind.

When something cannot be found, the report says so: a file that nobody announces and no gateway has is listed as not found. Ask the project's team, keep any originals you have, and run the program again later, as content sometimes comes back.

#### What is sent where

- The address (or the policy ID) goes to Koios, at api.koios.rest, which lists the tokens. Koios sees it together with your computer's IP address.
- After that only the CIDs of the files, never the address, go to the routing service at delegated-ipfs.dev and to the public gateways ipfs.filebase.io and gateway.pinata.cloud. They see your computer's IP address and which files you ask for.
- Nothing goes to Blockfrost in this mode, and nothing is pinned anywhere.

## What you end up with

The backup folder holds:

- `cars/`: one `.car` file for each CID, holding the original blocks of that file.
- `report.txt`: the report. Files that were pinned at Blockfrost but could not be saved are listed first, because those are at risk. If you pinned the files on a node, on Filebase or on Pinata, the report also says how many are pinned there and lists any that could not be.
- `manifest.json`: the program's record of progress.
- `repinit.log`: a log of each run.

A wallet or policy folder holds, in addition:

- `media/`: each file under a name that says its token, in the form `<fingerprint>_<role>.<extension>`. The extension comes from the file's own bytes, not from what the metadata claims.
- `index.csv`: one line for every token and file, with where it was found and whether it was saved. Files that can run script are marked.
- `others.csv`: the references outside the token's image, files and logo, and whether each was saved.
- `scan.txt`: the summary and the list of tokens read from Koios.
- `blocks/`: blocks kept while checking, which the backup reuses.
- The `cars/` folder and `report.txt` as above.

Files marked as able to run script (HTML and SVG) run it when you open them in a browser, and can load things from the internet, which shows your computer's IP address to whoever they name.

`report.txt`, `index.csv`, `scan.txt` and `repinit.log` of a wallet backup list the wallet's tokens or the CIDs of their files, from which anyone can find the wallet on the blockchain. The program's record, `manifest.json`, also holds the address, so that running again does not need it pasted.

**Keep this folder.** It is your copy of last resort. Make a second copy somewhere else, such as an external drive.

Each `.car` file is a standard CAR (version 1) file with the CID as its root, so any IPFS tool that imports CAR files can use it. On a Kubo node, for example, `ipfs dag import --pin-roots <file>` loads one and pins it.

## How it keeps your files safe

- It only reads from Blockfrost: it lists your pins and downloads files. It never deletes, unpins or changes anything there. In the wallet and policy mode it does not use Blockfrost at all.
- It never needs a recovery phrase or a key. At every question, anything that looks like one, or like a Blockfrost project ID, a Filebase token or a Pinata key, is refused before it is shown, sent or saved, and the program says so. Nothing is ever signed or moved.
- Every block is checked against its CID before it is saved, and a file is kept only when all of its blocks are present.
- It never deletes a backup it has made.
- A file counts as pinned on your node only after the program has read it back from the node, using only the blocks the node already holds, and checked every block. On Filebase, a file counts as pinned only after Filebase lists it as pinned in your bucket and the program has read back every block from Filebase and checked it.
- Your project ID is never written to disk: not to the backup folder, the log or the report. Neither is your Filebase token, your Pinata JWT, nor your node's API password, if it has one.
- Files saved in a wallet or policy backup are written from blocks the program has checked against their CIDs. A file whose blocks do not check is not saved. JavaScript files are saved as `.js.txt`.

For each CID, the program tries public IPFS gateways first, then your own IPFS node if you gave one. If neither has the file, in the Blockfrost mode it downloads the file from Blockfrost and rebuilds the blocks, and keeps the result only if it produces the original CID. The gateways are ipfs.filebase.io and gateway.pinata.cloud. The program spaces its requests to stay within their limits. When a gateway cuts a transfer off partway, the program keeps the blocks it already has, and the next pass asks only for what is missing. This holds in both modes.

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

Running the program again with the same folder skips everything already saved and tries the rest. Before pinning, it checks that the files an earlier run pinned on your node, on Filebase or on Pinata are still there, and pins any that are not. Files that failed on an earlier run are tried again after the ones never tried, so a few files that fail every time do not keep the rest from being pinned. If Blockfrost's daily request limit is reached, the program stops and tells you when you can continue.

Pressing Enter at the `Project ID` prompt uses the list of pins saved by an earlier run. This still works after Blockfrost closes, so a finished backup can be pinned on a node, on Filebase or on Pinata at any time.

For a wallet or policy folder, the program remembers which wallet or policy the folder is for, so you do not paste the address again, and it sends nothing to Koios unless you say to scan again. It asks again for the files the gateways turned away for coming too soon, and asks about the files nobody had only if you say yes. Files saved on an earlier run stay counted as saved, whatever you answer to the questions this time.

If you made a backup with version 0.2 and open the folder with this version, the program upgrades the folder's record and continues it. Version 0.2 refuses a record written by a newer version, so it cannot open that folder afterward. Keep using this version for it.

For repeat runs and support, these options can be given on the command line:

| Option | What it does |
|---|---|
| `-dir FOLDER` | Uses this backup folder without asking. |
| `-kubo ADDRESS` | Uses this IPFS node without asking, or `none` for no node. |
| `-filebase none` | Skips the Filebase step without asking. Blockfrost mode only. |
| `-pinata none` | Skips the Pinata step without asking. Blockfrost mode only. |
| `-gateways URL,URL` | Uses these gateways instead of the built-in list, or `none` for no gateways. |
| `-concurrency N` | Works on N files at once (default 4). |
| `-other none\|all\|FILE` | Wallet and policy backups: answers the question about references outside image, files and logo in advance. `none` saves none, `all` saves all, or give a file listing references one per line, as `others.csv` does. Content over 100 MB is still asked about. |
| `-reverify` | Checks every existing backup again and redoes any that fail, then pins and checks every file again on your node, on Filebase and on Pinata, if you use them. |
| `-no-wait` | On Windows, closes without waiting for Enter. |
| `-version` | Prints the version. |

## Checking the download

Each release includes `SHA256SUMS.txt`, with a checksum for every file. To check a download, compute its checksum and compare it with the line for that file:

- Windows (PowerShell): `Get-FileHash repinit-*-windows.exe`
- Mac: `shasum -a 256 repinit-*-mac-*.zip`
- Linux: `sha256sum -c SHA256SUMS.txt --ignore-missing`

## Problems

Open an issue at [github.com/crypto2099/repinit/issues](https://github.com/crypto2099/repinit/issues), and attach `report.txt` and `repinit.log` from the backup folder. They list your CIDs but never contain your project ID, Filebase token or Pinata key.

For a wallet or policy backup, those files, and `index.csv`, list the wallet's tokens or the CIDs of their files, from which anyone can find the wallet on the blockchain, and the report's folder line can show your computer's user name. An issue is public, so attach them only if that is acceptable, or describe the problem in words instead.

## Building from source

With Go 1.27.1 or later:

```
go build ./cmd/repinit
go test ./...
```

`scripts/release.sh VERSION` builds the release files from a commit tagged `vVERSION`.

## License

Apache License 2.0; see [LICENSE](LICENSE). The release files include the licenses of the software built into the program, in `THIRD_PARTY_LICENSES.txt`.
