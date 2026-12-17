#!/usr/bin/env python3
"""Apply or roll back a staged NanoDo update bundle."""
from pathlib import Path
import datetime
import hashlib
import json
import os
import shutil
import signal
import stat
import subprocess
import sys
import time
import zipfile


ROOT = Path("/mnt/UDISK/nanodo-updates")
FIRMWARE = Path("/usr/bin/nd-v26bx")
ALLOWED = {
    "nd-v26bx": (FIRMWARE, 0o755),
}


def write_json(path, value):
    temp = path.with_suffix(path.suffix + ".new")
    with temp.open("w", encoding="utf-8") as stream:
        json.dump(value, stream, separators=(",", ":"))
        stream.flush()
        os.fsync(stream.fileno())
    os.replace(temp, path)


def sha256(path):
    result = hashlib.sha256()
    with path.open("rb") as stream:
        for block in iter(lambda: stream.read(65536), b""):
            result.update(block)
    return result.hexdigest()


def read_package(path, extraction):
    with zipfile.ZipFile(path, "r") as package:
        names = package.namelist()
        if "manifest.json" not in names or len(names) > 4:
            raise ValueError("package_layout_invalid")
        manifest = json.loads(package.read("manifest.json").decode("utf-8"))
        if manifest.get("format") != "nanodo-update-v1":
            raise ValueError("package_format_invalid")
        target = str(manifest.get("target", ""))
        chipid = Path("/etc/chipid").read_text(encoding="utf-8").strip()
        if target not in ("*", chipid):
            raise ValueError("package_device_mismatch")
        files = manifest.get("files")
        if not isinstance(files, list) or len(files) != 1:
            raise ValueError("package_file_list_invalid")
        expected = {"manifest.json"}
        staged = []
        total = 0
        for entry in files:
            name = entry.get("name")
            if name not in ALLOWED or any(item[0] == name for item in staged):
                raise ValueError("package_contains_unsupported_file")
            archive_name = "payload/" + name
            expected.add(archive_name)
            size = int(entry.get("size", -1))
            if size <= 0 or size > 96 * 1024 * 1024:
                raise ValueError("package_file_size_invalid")
            total += size
            if total > 128 * 1024 * 1024:
                raise ValueError("package_size_limit_exceeded")
            output = extraction / name
            value = hashlib.sha256()
            copied = 0
            with package.open(archive_name, "r") as source, output.open("xb") as dest:
                while True:
                    block = source.read(65536)
                    if not block:
                        break
                    copied += len(block)
                    if copied > size:
                        raise ValueError("package_file_size_mismatch")
                    value.update(block)
                    dest.write(block)
                dest.flush()
                os.fsync(dest.fileno())
            if copied != size or value.hexdigest() != entry.get("sha256"):
                raise ValueError("package_file_hash_mismatch")
            destination, default_mode = ALLOWED[name]
            mode = 0o755
            staged.append((name, output, destination, mode))
        if set(names) != expected:
            raise ValueError("package_contains_unexpected_entries")
        if not any(name == "nd-v26bx" for name, *_ in staged):
            raise ValueError("firmware_binary_required")
        return manifest, staged


def process_map():
    result = {}
    for proc in Path("/proc").glob("[0-9]*"):
        try:
            name = Path(os.readlink(proc / "exe")).name
            parent = next(line.split()[1] for line in (proc / "status").read_text().splitlines()
                          if line.startswith("PPid:"))
            result[int(proc.name)] = (name, int(parent))
        except (OSError, StopIteration, ValueError):
            pass
    return result


def stop_firmware():
    processes = process_map()
    pids = [pid for pid, (name, _) in processes.items() if name == FIRMWARE.name]
    if len(pids) > 1:
        raise RuntimeError("multiple_firmware_processes")
    children = [pid for pid, (name, parent) in processes.items()
                if name in ("tinyvisionIpcV1", "ffmpeg") and parent in pids]
    for pid in pids:
        os.kill(pid, signal.SIGINT)
    for _ in range(100):
        alive = set(process_map())
        if all(pid not in alive for pid in pids):
            break
        time.sleep(0.1)
    if any(pid in process_map() for pid in pids):
        raise RuntimeError("firmware_stop_timeout")
    for pid in children:
        try:
            os.kill(pid, signal.SIGTERM)
        except ProcessLookupError:
            pass
    for _ in range(30):
        alive = set(process_map())
        if all(pid not in alive for pid in children):
            break
        time.sleep(0.1)
    if any(pid in process_map() for pid in children):
        raise RuntimeError("camera_child_stop_timeout")


def launch_firmware():
    log = Path("/tmp/nanodo-update-launch.log")
    with log.open("ab") as output:
        return subprocess.Popen([str(FIRMWARE)], cwd="/", stdin=subprocess.DEVNULL,
                                stdout=output, stderr=output, start_new_session=True)


def install_transaction(package_path):
    if not os.path.ismount("/mnt/UDISK"):
        raise RuntimeError("tf_card_not_mounted")
    ROOT.mkdir(mode=0o700, parents=True, exist_ok=True)
    try:
        previous = json.loads((ROOT / "state.json").read_text(encoding="utf-8"))
        if previous.get("state") in ("applying", "pending_confirmation"):
            raise RuntimeError("another_update_needs_confirmation")
    except FileNotFoundError:
        pass
    extraction = ROOT / "extract-current"
    if extraction.exists():
        shutil.rmtree(extraction)
    extraction.mkdir(mode=0o700)
    manifest, staged = read_package(package_path, extraction)
    update_id = datetime.datetime.now(datetime.timezone.utc).strftime("%Y%m%dT%H%M%SZ")
    backup = ROOT / ("backup-" + update_id)
    backup.mkdir(mode=0o700)
    saved = []
    for name, _, destination, _ in staged:
        if not destination.is_file():
            raise RuntimeError("update_target_missing:" + name)
        backup_file = backup / name
        shutil.copyfile(destination, backup_file)
        with backup_file.open("rb") as stream:
            os.fsync(stream.fileno())
        os.chmod(backup_file, stat.S_IMODE(destination.stat().st_mode))
        saved.append({"name": name, "path": str(destination), "mode": stat.S_IMODE(destination.stat().st_mode)})
    state = {"state": "applying", "id": update_id, "version": manifest["version"],
             "backup": str(backup), "files": saved}
    write_json(ROOT / "state.json", state)
    try:
        (ROOT / "staged.json").unlink()
    except FileNotFoundError:
        pass

    temporary = []
    try:
        for name, source, destination, mode in staged:
            temp = destination.with_name(destination.name + ".nanodo-new")
            shutil.copyfile(source, temp)
            os.chmod(temp, mode)
            with temp.open("rb") as stream:
                os.fsync(stream.fileno())
            temporary.append((temp, destination))
        stop_firmware()
        for temp, destination in temporary:
            os.replace(temp, destination)
        os.sync()
        write_json(ROOT / "health.json", {"id": update_id, "state": "waiting"})
        process = launch_firmware()
        deadline = time.time() + 60
        health = ROOT / "health.json"
        while time.time() < deadline:
            if process.poll() is not None:
                raise RuntimeError("new_firmware_exited")
            try:
                value = json.loads(health.read_text(encoding="utf-8"))
                if value.get("id") == update_id and value.get("state") == "healthy":
                    state["state"] = "pending_confirmation"
                    write_json(ROOT / "state.json", state)
                    log = Path("/tmp/nanodo-ota.log").open("ab")
                    subprocess.Popen([sys.executable, str(Path(__file__).resolve()), "watchdog", update_id],
                                     cwd="/", stdin=subprocess.DEVNULL, stdout=log,
                                     stderr=log, start_new_session=True)
                    log.close()
                    print("UPDATE_PENDING_CONFIRMATION", update_id, flush=True)
                    return
            except (OSError, ValueError):
                pass
            time.sleep(0.5)
        raise RuntimeError("new_firmware_health_timeout")
    except Exception as exc:
        state["state"] = "rolling_back"
        state["error"] = str(exc)[:160]
        write_json(ROOT / "state.json", state)
        try:
            stop_firmware()
        except Exception:
            pass
        for entry in saved:
            destination = Path(entry["path"])
            source = backup / entry["name"]
            temp = destination.with_name(destination.name + ".nanodo-rollback")
            shutil.copyfile(source, temp)
            os.chmod(temp, entry["mode"])
            os.replace(temp, destination)
        os.sync()
        launch_firmware()
        state["state"] = "rolled_back"
        write_json(ROOT / "state.json", state)
        raise
    finally:
        for temp, _ in temporary:
            try:
                temp.unlink()
            except OSError:
                pass


def confirmation_watchdog(update_id):
    deadline = time.time() + 300
    state_path = ROOT / "state.json"
    while time.time() < deadline:
        try:
            state = json.loads(state_path.read_text(encoding="utf-8"))
            if state.get("id") != update_id or state.get("state") != "pending_confirmation":
                return
        except (OSError, ValueError):
            return
        time.sleep(2)
    try:
        state = json.loads(state_path.read_text(encoding="utf-8"))
        if state.get("id") == update_id and state.get("state") == "pending_confirmation":
            rollback(update_id)
    except Exception as exc:
        print("UPDATE_WATCHDOG_FAILED", str(exc)[:160], flush=True)


def rollback(update_id):
    state_path = ROOT / "state.json"
    state = json.loads(state_path.read_text(encoding="utf-8"))
    if state.get("id") != update_id or state.get("state") not in ("pending_confirmation", "committed"):
        raise ValueError("rollback_not_available")
    backup = Path(state["backup"])
    stop_firmware()
    for entry in state["files"]:
        destination = Path(entry["path"])
        temp = destination.with_name(destination.name + ".nanodo-rollback")
        shutil.copyfile(backup / entry["name"], temp)
        os.chmod(temp, entry["mode"])
        os.replace(temp, destination)
    os.sync()
    launch_firmware()
    state["state"] = "rolled_back"
    write_json(state_path, state)


def main():
    operation = sys.argv[1]
    ROOT.mkdir(mode=0o700, parents=True, exist_ok=True)
    if operation == "apply":
        install_transaction(Path(sys.argv[2]))
    elif operation == "watchdog":
        confirmation_watchdog(sys.argv[2])
    elif operation == "validate":
        extraction = ROOT / "validate-current"
        if extraction.exists():
            shutil.rmtree(extraction)
        extraction.mkdir(mode=0o700)
        manifest, staged = read_package(Path(sys.argv[2]), extraction)
        details = {"state": "staged", "version": manifest["version"],
                   "target": manifest["target"],
                   "files": [{"name": name, "size": path.stat().st_size}
                             for name, path, _, _ in staged]}
        write_json(ROOT / "staged.json", details)
        shutil.rmtree(extraction)
        print(json.dumps(details))
    elif operation == "rollback":
        rollback(sys.argv[2])
    elif operation == "commit":
        state_path = ROOT / "state.json"
        state = json.loads(state_path.read_text(encoding="utf-8"))
        if state.get("id") != sys.argv[2] or state.get("state") != "pending_confirmation":
            raise ValueError("update_not_pending_confirmation")
        state["state"] = "committed"
        write_json(state_path, state)
    elif operation == "status":
        try:
            state = json.loads((ROOT / "state.json").read_text(encoding="utf-8"))
            if state.get("state") not in ("applying", "pending_confirmation"):
                try:
                    staged = json.loads((ROOT / "staged.json").read_text(encoding="utf-8"))
                    print(json.dumps(staged))
                    return
                except (OSError, ValueError):
                    pass
            print(json.dumps(state))
        except (OSError, ValueError):
            try:
                print((ROOT / "staged.json").read_text(encoding="utf-8"))
            except (OSError, ValueError):
                print('{"state":"none"}')
    else:
        raise ValueError("unknown_operation")


if __name__ == "__main__":
    try:
        main()
    except Exception as error:
        print("UPDATE_FAILED", str(error)[:160], flush=True)
        raise
