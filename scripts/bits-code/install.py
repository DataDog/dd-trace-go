#!/usr/bin/env python3
"""Install this checkout's Bits Code hook commands without replacing its settings."""

import argparse
import copy
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request


REPO_ID = "github.com/datadog/dd-trace-go"
SCRIPT_DIR = Path(__file__).resolve().parent
SCRIPT_PATH = "scripts/bits-code"
ENDPOINT = "/api/unstable/codegen/repo-config"


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def request(domain, payload=None):
    query = "?" + urllib.parse.urlencode({"id": REPO_ID, "include_setup_logs": "false"})
    url = "https://" + domain + ENDPOINT + (query if payload is None else "")
    headers = {"Authorization": "Bearer " + os.environ["DD_APP_KEY"]}
    data = None
    if payload is not None:
        headers["Content-Type"] = "application/json"
        data = json.dumps(payload).encode()
    opener = urllib.request.build_opener(NoRedirect())
    with opener.open(urllib.request.Request(url, data=data, headers=headers), timeout=60) as response:
        return json.load(response)


def proposed_config(current):
    if current.get("repo_id", "").lower() != REPO_ID:
        raise ValueError("The server returned a different repository")
    setup = current.get("setup_command")
    if not isinstance(setup, dict) or setup.get("mode") not in (None, "custom"):
        raise ValueError("An existing custom setup configuration is required")
    payload = {"repo_id": current["repo_id"], "setup_command": copy.deepcopy(setup)}
    payload["setup_command"]["command"] = "bash " + SCRIPT_PATH + "/setup.sh"
    if (SCRIPT_DIR / "update.sh").is_file():
        payload["maintenance_command"] = {"command": "bash " + SCRIPT_PATH + "/update.sh"}
    return payload


def commands_match(current, payload):
    return all(current.get(key) == value for key, value in payload.items() if key != "repo_id")


def save_backup(filename, current):
    descriptor = os.open(filename, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(descriptor, "w") as backup:
        json.dump(current, backup, indent=2)
        backup.write("\n")


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--domain", required=True, help="Datadog organization domain")
    parser.add_argument("--apply", action="store_true", help="Save the hook commands (default: preview)")
    parser.add_argument(
        "--backup", type=Path, help="New private backup file outside the repository; required with --apply"
    )
    parser.add_argument("--authenticated", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args(argv)
    domain_pattern = (
        r"[a-z0-9-]+(?:\.[a-z0-9-]+)*\."
        r"(?:datadoghq\.com|datadoghq\.eu|datad0g\.com|ddog-gov\.com)"
    )
    if not re.fullmatch(domain_pattern, args.domain):
        parser.error("--domain must be a Datadog organization hostname")
    if args.apply and args.backup is None:
        parser.error("--apply requires --backup")
    if args.backup is not None:
        checkout = SCRIPT_DIR.parents[1]
        if args.backup.resolve().is_relative_to(checkout):
            parser.error("--backup must be outside the repository")
    if not args.authenticated:
        return subprocess.call(
            [
                "dd-auth",
                "--domain",
                args.domain,
                "--",
                sys.executable,
                str(Path(__file__).resolve()),
                *(sys.argv[1:] if argv is None else argv),
                "--authenticated",
            ]
        )
    current = request(args.domain)
    payload = proposed_config(current)
    if commands_match(current, payload):
        print("Bits Code hook commands are already installed.")
        return 0
    print("Repository: " + REPO_ID)
    print("Setup: " + payload["setup_command"]["command"])
    if "maintenance_command" in payload:
        print("Update: " + payload["maintenance_command"]["command"])
    else:
        print("Update: preserve the existing setting (no update hook is supplied).")
    if not args.apply:
        print("Preview only. Re-run with --apply --backup /private/path/config.json to save.")
        return 0
    save_backup(args.backup, current)
    if request(args.domain) != current:
        raise ValueError("Settings changed during installation; preview again before saving")
    saved = request(args.domain, payload)
    if not commands_match(saved, payload):
        raise ValueError("The server did not confirm the requested configuration; inspect settings and backup")
    print("Saved hook commands. Backup: " + str(args.backup))
    print("Verify fresh setup, snapshot restore, and older branches before relying on these hooks.")
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except urllib.error.HTTPError as error:
        sys.exit("Bits Code API request failed (HTTP %s); settings may need inspection." % error.code)
    except (OSError, ValueError, KeyError) as error:
        sys.exit(str(error))
