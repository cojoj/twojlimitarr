"""Exercise a populated 0.1.1 upgrade in the disposable Compose installation."""

import json
import os
import sqlite3
import subprocess
from contextlib import closing
from pathlib import Path
from urllib.request import Request, urlopen


DATABASE = Path("state/adapter-go.db")
JOB = {
    "ID": "SABnzbd_nzo_" + "a" * 32,
    "SourceID": f"{1:064x}",
    "EpisodeKey": "1:1:1",
    "Name": "Fixture.S01E01",
    "Category": "tv",
    "Size": 1024 * 1024,
    "Status": "Paused",
}


def seed(db):
    db.executescript("""
        PRAGMA journal_mode=WAL;
        PRAGMA application_id=1414285127;
        PRAGMA user_version=2;
        CREATE TABLE sources(id TEXT PRIMARY KEY, data TEXT NOT NULL);
        CREATE TABLE jobs(id TEXT PRIMARY KEY, episode_key TEXT NOT NULL,
                          status TEXT NOT NULL, archived INTEGER NOT NULL, data TEXT NOT NULL);
        CREATE UNIQUE INDEX one_episode ON jobs(episode_key) WHERE archived=0;
        CREATE TABLE releases(id TEXT PRIMARY KEY, first_seen INTEGER NOT NULL);
        CREATE TABLE checks(episode_key TEXT PRIMARY KEY, checked INTEGER NOT NULL);
    """)
    # Enough rows to force SQLite to use temporary storage during the upgrade.
    sources = {}
    for episode in range(1, 2049):
        source_id = f"{episode:064x}"
        sources[source_id] = json.dumps({
            "id": source_id,
            "filename": f"Fixture.S01E{episode:02d}.mkv",
            "url": f"https://example.invalid/{episode}",
            "size": JOB["Size"],
            "series_id": 1,
            "season": 1,
            "episode": episode,
        }).encode()
    db.executemany("INSERT INTO sources VALUES (?, ?)", sources.items())
    db.execute("INSERT INTO releases VALUES (?, unixepoch())", (JOB["SourceID"],))
    db.execute(
        "INSERT INTO jobs VALUES (?, ?, ?, 0, ?)",
        (JOB["ID"], JOB["EpisodeKey"], JOB["Status"], json.dumps(JOB).encode()),
    )
    db.commit()
    return sources


def check_queue():
    request = Request(
        "http://127.0.0.1:8486/api?mode=queue&output=json",
        headers={"X-Api-Key": os.environ["ADAPTER_API_KEY"]},
    )
    with urlopen(request, timeout=10) as response:
        (slot,) = json.load(response)["queue"]["slots"]
    assert slot["nzo_id"] == JOB["ID"]
    assert slot["status"] == JOB["Status"]
    assert slot["filename"] == JOB["Name"]
    assert slot["cat"] == JOB["Category"]


def check_database(db, sources):
    assert db.execute("PRAGMA integrity_check").fetchall() == [("ok",)]
    assert db.execute("PRAGMA user_version").fetchone() == (12,)
    assert db.execute("SELECT COUNT(*) FROM transfer_audit").fetchone() == (0,)
    assert db.execute("SELECT file, job_id, cost, free FROM retry_files").fetchall() == []
    assert db.execute("SELECT season, title, tvdb, seen FROM tvmaze_titles").fetchall() == []
    assert db.execute("SELECT reported, available, pending, confirm_at FROM transfer_balance").fetchall() == [(None, None, 0, 0)]
    rows = db.execute("SELECT id, data, seen FROM sources").fetchall()
    assert len(rows) == len(sources)
    for source_id, data, seen in rows:
        assert seen > 0 and data == sources[source_id], f"Changed source {source_id}"
    assert db.execute("SELECT id FROM releases WHERE last_seen=first_seen AND first_seen>0").fetchall() == [(JOB["SourceID"],)]
    (job,) = db.execute("SELECT id, episode_key, status, archived, data, updated FROM jobs")
    job_id, episode_key, status, archived, data, updated = job
    assert (job_id, episode_key, status) == (JOB["ID"], JOB["EpisodeKey"], JOB["Status"])
    assert not archived and updated > 0
    assert json.loads(data) == JOB, "Changed job payload"


def main():
    if Path.cwd() != (Path(os.environ["RUNNER_TEMP"]) / "twojlimitarr-install-test").resolve():
        raise SystemExit("Run in the disposable Compose installation")
    DATABASE.parent.mkdir()
    with closing(sqlite3.connect(DATABASE)) as db:
        sources = seed(db)
    subprocess.run(["docker", "compose", "up", "-d", "--wait", "--wait-timeout", "60"], check=True)
    container = subprocess.check_output(
        ["docker", "compose", "ps", "-q", "twojlimitarr"], text=True
    ).strip()
    readonly = subprocess.check_output(
        ["docker", "inspect", "-f", "{{.HostConfig.ReadonlyRootfs}}", container]
    )
    assert readonly.strip() == b"true", "The root filesystem must remain read-only"
    check_queue()
    subprocess.run(["docker", "compose", "stop", "twojlimitarr"], check=True)
    with closing(sqlite3.connect(f"file:{DATABASE}?mode=ro", uri=True)) as db:
        check_database(db, sources)


if __name__ == "__main__":
    main()
