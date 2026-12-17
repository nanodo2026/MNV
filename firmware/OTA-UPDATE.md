# NanoDo WebRTC firmware update

This source adds an `.ndu` package upload over the existing WebRTC data channel. The package is staged on the TF card, checked on the device, and applied only after an explicit action in the WebApp.

## Package contents

- Required and only payload: `/usr/bin/nd-v26bx` firmware executable.
- Excluded: `conf.yaml`, `tdl_env.sh`, `S40network`, `S90tdrtc`, Wi-Fi credentials, `mqtt.json`, and all other settings.

Create a package from PowerShell in `firmware-add-mqtt`:

```powershell
python .\make-update-package.py `
  --version 2026.11.08-1 `
  --target '*' `
  --firmware .\nd-v26bx `
  --output .\release\nanodo-2026.11.08-1.ndu
```

For a device-specific release, set `--target` to the value stored in `/etc/chipid` instead of `*`.

## Device flow

1. WebApp sends the package in 32 KB blocks with one block outstanding at a time.
2. NanoDo writes to `/mnt/UDISK/nanodo-updates/upload.part`, verifies the transfer hash, then validates package layout, target device, file allowlist, sizes, and each payload hash.
3. The operator reviews the version and file list and explicitly clicks **Apply update**.
4. NanoDo backs up `/usr/bin/nd-v26bx` under `/mnt/UDISK/nanodo-updates/backup-<UTC>` before atomically replacing it.
5. The previous process is stopped and the new firmware is started. It must remain running and obtain a local IP within 60 seconds. Otherwise the helper restores the backed-up main program and restarts it.
6. A healthy update enters a five-minute confirmation window. **Keep this version** commits it; otherwise the watchdog restores the backup. A manual **Roll back** action is available during confirmation.

The helper uses the device's existing `python3`. Package upload and backup require `/mnt/UDISK` to be mounted. The webapp status survives a WebRTC reconnect because it is read from the TF card.

## Current limits

- This implementation does not modify boot scripts, network setup, device credentials, or the MQTT broker configuration.
- SHA-256 detects accidental corruption. It does not authenticate the publisher; production releases should add an Ed25519 signature and protect the signing key outside this workspace.
- If power is lost during file replacement, the backup remains on TF, but automatic recovery before the firmware starts requires a boot-time recovery hook. Do not use this first version to update boot or network scripts.
- First deployment still needs a device-side compatibility check for the `python3` runtime and a supervised test on one NanoDo before distributing packages.
