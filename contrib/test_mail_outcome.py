#!/usr/bin/env python3
"""mail-outcome.py against a real notmuch database and a stand-in mail-classifier
that, like the real one, gives every message of a thread the same tags."""
import json, os, subprocess, sys, tempfile, unittest
from pathlib import Path

PROGRAM = Path(__file__).with_name("mail-outcome.py")
CONTRACT = {
    "stateTagPrefix": "state/", "domainTagPrefix": "domain/", "completedTag": "workflow/done",
    "classifiedTag": "classified", "fallbackState": "dont-know",
    "states": ["do", "dont-know", "did", "look", "junk"], "domains": ["family", "work"],
}
CLASSIFIER = r'''#!%s
import json, os, re, signal, subprocess, sys
from pathlib import Path
root, args, raw = Path(%r), sys.argv[1:], sys.stdin.read()
with (root / "calls").open("a") as calls:
    calls.write(json.dumps(args) + "\n")
mode = (root / "mode").read_text() if (root / "mode").exists() else ""
if mode == "race":   # a sync brought a reply after the caller had looked
    (root / "mode").unlink()
    subprocess.run([str(root / "deliver-late")], check=True)
    sys.exit(67)
if mode == "refuse":
    sys.exit("the ledger is locked")
state = args[args.index("--state") + 1] if "--state" in args else None
if args[0] == "transition":
    ops = ["+workflow/done", "+classified", "-inbox", "-unread", "-state/do", "-state/look", "-state/dont-know",
           "+trash" if "trash" in args else "+archive"]
elif args[0] == "reopen":
    ops = ["-workflow/done", "-classified", "+inbox", "-archive", "-trash", "+state/dont-know"]
elif state:
    ops = ["+state/" + state, "-workflow/done", "+inbox", "-archive", "-trash"]
else:
    ops = ["+domain/" + args[args.index("--domain") + 1]]
for mid in re.findall(r"(?m)^Message-ID: <(.*)>", raw):
    subprocess.run(["notmuch", "tag", *ops, "--", "thread:{id:" + mid + "}"], check=True)
if mode == "kill":
    os.kill(os.getpid(), signal.SIGKILL)
'''


class MailOutcome(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)
        for part in ("cur", "new", "tmp"):
            (self.root / "mail/inbox" / part).mkdir(parents=True)
        (self.root / "config").write_text(
            f"[database]\npath={self.root}/mail\n[user]\nprimary_email=me@x.example\n[new]\ntags=\n")
        (self.root / "contract").write_text(json.dumps(CONTRACT))
        (self.root / "bin").mkdir()
        classifier = self.root / "bin/mail-classifier"
        classifier.write_text(CLASSIFIER % (sys.executable, str(self.root)))
        classifier.chmod(0o755)
        self.action = self.root / "action"
        self.action.mkdir()
        self.env = {**os.environ, "NOTMUCH_CONFIG": str(self.root / "config"),
                    "PATH": f"{self.root}/bin:{os.environ['PATH']}",
                    "XDG_STATE_HOME": str(self.root / "state"),
                    "AERC_ACTION": "7", "AERC_ACTION_DIR": str(self.action)}
        self.minute = 0

    def nm(self, *args):
        return subprocess.run(["notmuch", *args], env=self.env, check=True, capture_output=True, text=True).stdout

    def message(self, mid, *tags, sender="bob@x.example", parent=None):
        self.minute += 1
        refs = f"In-Reply-To: <{parent}@t>\nReferences: <{parent}@t>\n" if parent else ""
        (self.root / f"mail/inbox/cur/{mid}:2,").write_text(
            f"From: {sender}\nTo: me@x.example\nMessage-ID: <{mid}@t>\n{refs}Subject: about {mid}\n"
            f"Date: Thu, 1 Oct 2026 12:{self.minute:02}:00 +0000\n\ntext\n")
        self.nm("new", "--quiet")
        if tags:
            self.nm("tag", *("+" + tag for tag in tags), "--", f"id:{mid}@t")

    def look(self, *seen):
        """Eric opens the folder, which lists these messages."""
        (self.action / "seen").write_text("\n".join(f"{mid}@t" for mid in seen))
        count, uuid, revision = self.nm("count", "--lastmod", "*").split()
        (self.action / "revision").write_text(f"{uuid} {revision}")

    def run_it(self, *args, on=("a",), **kwargs):
        raw = b"".join(b"From aerc Thu Jan  1 00:00:00 1970\nMessage-ID: <%s@t>\n\n" % mid.encode() for mid in on)
        streams = {"stdout": subprocess.PIPE, "stderr": subprocess.PIPE, **kwargs}
        return subprocess.run([sys.executable, str(PROGRAM), "--contract", str(self.root / "contract"), *args],
                              input=raw, env=self.env, **streams)

    def mode(self, mode):
        (self.root / "mode").write_text(mode)

    def calls(self):
        path = self.root / "calls"
        return [json.loads(line) for line in path.read_text().splitlines()] if path.exists() else []

    def tags(self, mid):
        return set(self.nm("search", "--exclude=false", "--output=tags", f"id:{mid}@t").split())

    def notice(self):
        path = self.action / "notice"
        return path.read_text() if path.exists() else ""

    def test_archive_and_undo(self):
        self.message("a", "inbox", "unread", "state/do")
        self.look("a")
        before = self.nm("dump")
        self.assertEqual(self.run_it("done").returncode, 0)
        self.assertEqual(self.calls()[0][:4], ["transition", "--outcome", "done", "--expected-fingerprint"])
        self.assertNotIn("inbox", self.tags("a"))
        self.assertEqual(self.run_it("undo").returncode, 0)
        self.assertEqual(self.nm("dump"), before)

    def test_a_reply_that_came_after_the_list_stops_it(self):
        self.message("a", "inbox", "state/do")
        self.look("a")
        self.message("late", "inbox", "unread", parent="a")
        before = self.nm("dump")
        done = self.run_it("done")
        self.assertEqual(done.returncode, 1)
        self.assertIn(b"about late", done.stderr)
        self.assertEqual((self.calls(), self.nm("dump")), ([], before))

    def test_a_reply_that_comes_while_it_runs_stops_it(self):
        self.message("a", "inbox", "state/do")
        self.look("a")
        late = self.root / "mail/inbox/cur/late:2,"
        script = self.root / "deliver-late"
        script.write_text(
            f"#!/bin/sh\nprintf 'From: bob@x.example\\nMessage-ID: <late@t>\\nIn-Reply-To: <a@t>\\n"
            f"References: <a@t>\\nSubject: about late\\n\\ntext\\n' > '{late}'\n"
            "notmuch new --quiet; notmuch tag +inbox +unread -- id:late@t\n")
        script.chmod(0o755)
        self.mode("race")
        self.assertEqual(self.run_it("done").returncode, 1)
        self.assertEqual(len(self.calls()), 1)
        self.assertLessEqual({"inbox", "unread"}, self.tags("late"))
        self.assertIn("inbox", self.tags("a"))

    def test_old_unread_mail_outside_a_search_does_not_stop_it(self):
        self.message("a", "inbox", "state/do")
        self.message("old", "inbox", "unread", parent="a")
        self.look("a")
        self.assertEqual(self.run_it("done").returncode, 0)

    def test_my_own_new_mail_does_not_stop_it(self):
        self.message("a", "inbox", "state/do")
        self.look("a")
        self.message("mine", "inbox", "unread", parent="a", sender="Me <me@x.example>")
        self.assertEqual(self.run_it("done").returncode, 0)

    def test_undo_gives_each_message_its_own_tags(self):
        self.message("a", "archive", "state/look")
        self.message("mine", "sent", parent="a", sender="me@x.example")
        self.message("new", "inbox", "unread", "state/dont-know", parent="a")
        self.look("a", "mine", "new")
        before = self.nm("dump")
        self.assertEqual(self.run_it("trash").returncode, 0)
        self.assertNotEqual(self.nm("dump"), before)
        self.assertEqual(self.run_it("undo").returncode, 0)
        self.assertEqual(self.nm("dump"), before)
        self.assertIn("Proton moves whole conversations", self.notice())

    def test_undo_leaves_mail_that_came_later_alone(self):
        self.message("a", "inbox", "state/do")
        self.look("a")
        self.run_it("done")
        self.message("late", "inbox", "unread", "state/dont-know", parent="a")
        self.assertEqual(self.run_it("undo").returncode, 0)
        self.assertLessEqual({"inbox", "unread", "state/dont-know"}, self.tags("late"))

    def test_domain_that_was_not_there_before(self):
        self.message("a", "inbox", "state/do")
        self.look("a")
        before = self.nm("dump")
        self.assertEqual(self.run_it("domain", "work").returncode, 0)
        self.assertEqual(self.run_it("undo").returncode, 0)
        self.assertEqual(self.nm("dump"), before)
        self.assertIn("remembers your choice", self.notice())

    def test_one_of_two_refused_is_said_and_only_the_other_undone(self):
        self.message("a", "inbox", "state/do")
        self.message("b", "inbox", "state/look")
        self.look("a", "b")
        self.message("late", "inbox", "unread", parent="b")
        before = self.nm("dump")
        self.assertEqual(self.run_it("done", on=("a", "b")).returncode, 0)
        self.assertIn("1 of 2 conversations were left", self.notice())
        self.assertIn("inbox", self.tags("b"))
        self.assertEqual(self.run_it("undo", on=("a", "b")).returncode, 0)
        self.assertEqual(self.nm("dump"), before)

    def test_nothing_changes_when_undo_could_not_be_recorded(self):
        self.message("a", "inbox", "state/do")
        self.look("a")
        undo = self.root / "state/aerc/undo"
        undo.mkdir(parents=True)
        (undo / "7.tmp").symlink_to("/dev/full")   # full disk
        done = self.run_it("done")
        self.assertEqual((done.returncode, self.calls()), (1, []))
        self.assertIn(b"Nothing was changed", done.stderr)

    def test_a_full_disk_does_not_turn_done_into_failed(self):
        self.message("a", "inbox", "state/do")
        self.look("a")
        with open("/dev/full", "wb") as full:
            self.assertEqual(self.run_it("done", stdout=full, stderr=full).returncode, 0)

    def test_a_killed_classifier_is_an_unknown_result(self):
        self.message("a", "inbox", "state/do")
        self.look("a")
        self.mode("kill")
        self.assertEqual(self.run_it("done").returncode, 128)

    def test_a_refusal_keeps_its_reason(self):
        self.message("a", "inbox", "state/do")
        self.look("a")
        self.mode("refuse")
        done = self.run_it("done")
        self.assertEqual(done.returncode, 1)
        self.assertIn(b"the ledger is locked", done.stderr)


if __name__ == "__main__":
    unittest.main()
