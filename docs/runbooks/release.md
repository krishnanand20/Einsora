# Cut a release

How a maintainer publishes a version of Einsora: archives for macOS (Apple Silicon) and Linux,
`.deb` and `.rpm` packages, the source, signed checksums, and SBOMs on GitHub, and the Homebrew
formula in the tap ([ADR-0023](../adr/0023-releases-and-packaging.md)).
`.github/workflows/release.yml` does the work when a version tag is pushed; nothing is built on a
laptop.

> **Status:** used for `v0.1.0-rc.1` (2026-11-03) and `v0.1.0-rc.2` (2026-12-05); rc.1 was checked on a Mac with `install.sh` and its
> Sigstore signature, and rc.2 on Linux (arm64, 2026-12-20) with `install.sh`, the `.deb`, the `.rpm`'s
> contents, and `einsora service`. That check found rc.2's `checksums.txt` names its packages
> `0.1.0~rc.2`, which GitHub renamed `0.1.0.rc.2`, so `--ignore-missing` skips them; later releases
> name them as GitHub does (for rc.2, check them with `sed 's/~/./' checksums.txt | sha256sum --check --ignore-missing`). The pipeline is checked on every pull request
> by a snapshot build (the `packaging` job in CI), which publishes nothing, and the formula is
> built and installed from every commit (the `macos` job).

The Swift program that runs VMs on Macs ([ADR-0047](../adr/0047-linux-vms-on-macs.md)) can be built only on one, so a macOS
job, `vm-helper`, builds and signs it (ad hoc, with no Apple account), and the `release` job builds it into `einsora` for
macOS. If that job fails, nothing is published.

macOS builds aren't notarized: Einsora doesn't pay for an Apple Developer Program membership. A Mac
runs them when they're installed with `install.sh` or Homebrew, but not when they're downloaded with
a browser, and the release notes say so. Never work around this by removing the quarantine flag.

## Once: the Homebrew tap

The release works without it; the formula is published once it's set up.

1. Create a public repository `krishnanand20/homebrew-tap` with a `main` branch (an empty README is
   enough).
2. Create a [fine-grained GitHub token](https://github.com/settings/personal-access-tokens/new) with
   access to that repository only, and **Contents: Read and write**. Give it an expiry, and note it
   so you can renew it.
3. Add it to the Einsora repository's Actions secrets
   (**Settings → Secrets and variables → Actions**) as `HOMEBREW_TAP_TOKEN`.

Users then install with `brew install krishnanand20/tap/einsora`, which builds from source.

## Each release

1. Make sure `main` is green in CI, including the `packaging` job.
2. Pick the version: `v0.MINOR.PATCH` while Einsora is pre-1.0. A tag with a suffix, such as
   `v0.2.0-rc.1`, is published as a pre-release, and the formula isn't updated. Make the first release
   of all a pre-release (`v0.1.0-rc.1`): the release notes and signing run only for a real tag, so
   that's their first test. `latest` and `install.sh` skip pre-releases; try it with
   `EINSORA_VERSION=v0.1.0-rc.1`.
3. Tag the commit on `main` and push the tag:

   ```bash
   git checkout main && git pull
   git tag -a v0.1.0 -m "Einsora v0.1.0"
   git push origin v0.1.0
   ```

   The workflow refuses a tag on a commit that isn't on `main`.
4. Watch the **release** workflow in the Actions tab. Its `vm-helper` job can wait a while for one
   of GitHub's Macs. For a full release, its `homebrew` job
   publishes the formula, or says it couldn't because `HOMEBREW_TAP_TOKEN` isn't set.
5. Check the release on GitHub. Expect these files:
   - three archives, `einsora_darwin_arm64.tar.gz`, `einsora_linux_amd64.tar.gz`, and
     `einsora_linux_arm64.tar.gz`, each with an `.sbom.json`;
   - two `.deb` and two `.rpm` packages (a pre-release's are named like `einsora_0.1.0.rc.2_arm64.deb`,
     though the version inside is `0.1.0~rc.2`, which sorts before `0.1.0`);
   - the source, `einsora-0.1.0.tar.gz`;
   - `checksums.txt` and `checksums.txt.sigstore.json`; every name in `checksums.txt` is a file
     here (CI's `packaging` job checks this on every snapshot).

## Check it

On a Mac and on a Linux machine:

```bash
curl -fsSL https://einsora.com/install.sh | sh     # says it checked the SHA-256
einsora version                                     # einsora 0.1.0 (commit …)
```

On the Mac, `einsora up`'s log mustn't say that `macos-vz` isn't available; launch a VM to be sure
([quickstart](00-quickstart.md#run-a-vm-on-a-mac)).

On the Linux machine, also install the package for its distribution (`sudo dpkg -i ./einsora_*.deb`,
or `sudo dnf install ./einsora-*.rpm`), then run `einsora service install` and `einsora service status`,
create the owner with `einsora setup -email you@example.com` while it runs (the machine registers
within a minute, with no restart), and finish with `einsora service uninstall`.

With [cosign](https://docs.sigstore.dev/cosign/system_config/installation/) installed, the script
checks the signature too, and says so. To check by hand, follow the release notes' **Verify**
section. For a full release with the tap set up, also try `brew install krishnanand20/tap/einsora`
(it builds for a few minutes) and `brew test einsora`.

## If something's wrong

- **The workflow failed before publishing:** fix it on `main`, delete the tag
  (`git push --delete origin v0.1.0`, then `git tag -d v0.1.0`), and tag again.
- **A published release is broken:** don't replace its files, which people may have already
  verified. Mark it as a pre-release on GitHub, so `latest` points elsewhere, and release a new patch
  version, which also replaces the formula.
- **The `homebrew` job failed** (an expired token, say): fix it, then re-run that job from the
  Actions tab. The release itself is already published.
