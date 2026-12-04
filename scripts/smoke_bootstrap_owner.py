#!/usr/bin/env python3
"""Exercise actual local-only tongctl first-owner bootstrap on ephemeral SQLite."""
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile

if __name__ == "__main__" and (sys.flags.isolated or getattr(sys.flags, "safe_path", False)):
    sys.path.insert(0, str(Path(__file__).resolve().parent))

from smoke_environment import child_environment, require

PASSWORD = b"CI-only-high-entropy-example-password-do-not-use\n"


def command(binary, path, enable):
    args = [binary, "bootstrap-owner", "--db", str(path),
            "--username", "test_owner", "--tenant", "CI ephemeral tenant",
            "--password-stdin"]
    env = child_environment()
    if enable:
        env["TONG_ALLOW_LOCAL_OWNER_BOOTSTRAP"] = "yes"
    else:
        env.pop("TONG_ALLOW_LOCAL_OWNER_BOOTSTRAP", None)
    return subprocess.run(args, input=PASSWORD, capture_output=True,
                          check=False, env=env, timeout=30)


def main(binary):
    binary = str(Path(binary).resolve())
    with tempfile.TemporaryDirectory(prefix="tong-bootstrap-lab-") as folder:
        db_file = Path(folder) / "private" / "panel.db"
        disabled = command(binary, db_file, False)
        require(disabled.returncode != 0, "bootstrap did not require explicit opt-in")
        require(not db_file.exists(), "disabled bootstrap created a database")

        first = command(binary, db_file, True)
        require(first.returncode == 0, "enabled owner bootstrap failed")
        require(b"local owner created" in first.stdout, "bootstrap omitted the owner creation notice")
        require(PASSWORD.strip() not in first.stdout + first.stderr,
                "bootstrap output contained the supplied password")
        require(db_file.stat().st_mode & 0o077 == 0, "database permissions allow group or world access")
        require(db_file.parent.stat().st_mode & 0o077 == 0, "database directory is not private")

        with sqlite3.connect(str(db_file)) as con:
            require(con.execute("PRAGMA user_version").fetchone()[0] == 14,
                    "bootstrap database has an unexpected migration version")
            owner = con.execute(
                "SELECT i.username,i.password_phc,m.role FROM identities i "
                "JOIN memberships m ON m.identity_id=i.id").fetchone()
            require(owner is not None, "bootstrap database omitted the owner membership")
            user, phc, role = owner
            require(user == "test_owner" and role == "owner", "bootstrap owner membership did not match")
            require(isinstance(phc, str) and phc.startswith("$argon2id$v=19$"),
                    "bootstrap credential did not use the expected Argon2id format")
            audit_count = con.execute(
                "SELECT count(*) FROM audit_events "
                "WHERE action='owner.bootstrap' AND actor_kind='user'").fetchone()[0]
            require(audit_count == 1, "bootstrap did not record exactly one user audit event")
        second = command(binary, db_file, True)
        require(second.returncode != 0, "second privileged owner bootstrap succeeded")
        with sqlite3.connect(str(db_file)) as con:
            require(con.execute("SELECT count(*) FROM identities").fetchone()[0] == 1,
                    "identity count changed after the denied bootstrap")
            require(con.execute("SELECT count(*) FROM audit_events").fetchone()[0] == 1,
                    "audit count after the denied bootstrap did not match")
        print("PASS: real tongctl local owner bootstrap, 0600 SQLite, Argon2id, "
              "audited single use and denial without opt-in")


if __name__ == "__main__":
    if len(sys.argv) != 2:
        raise SystemExit("usage: python3 scripts/smoke_bootstrap_owner.py /path/to/tongctl")
    main(sys.argv[1])
