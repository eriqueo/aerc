"""Record a mail decision through mail-classifier, and take it back.

aerc's :act runs `mail-outcome done|trash|state S|domain D` with the selected
messages on stdin, and `mail-outcome undo` with the same messages and the same
AERC_ACTION to revert it.

The classifier decides about whole threads; Eric decides about the messages he
sees. The two differ when a reply arrives while the action waits for a sync. So
each thread goes to the classifier with the fingerprint of the mail that was
checked here, which it compares while it holds the sync lock, and a thread with
unread mail that arrived after Eric's list was made stays as it is.

aerc says in $AERC_ACTION_DIR what the list held: `seen` has the message IDs, and
`revision` the state of the notmuch database. Old mail that a search does not
match is not in `seen`, but it has not changed since `revision`. This command
changes all mail of a thread, so it leaves the IDs that were not new in `known`,
and aerc adds them to `seen` for the actions that follow.

The tags of every message are kept on disk until the undo, which puts them back
one by one: the classifier would give all messages of a thread the same ones.

What is left undone is said on stderr when nothing was done, and otherwise in
`$AERC_ACTION_DIR/notice`, which aerc shows until it is dismissed. An exit status
of 128 or more tells aerc that something may have been done.
"""
import argparse, hashlib, json, os, re, subprocess, sys, time
from collections import Counter
from email import message_from_bytes
from email.utils import getaddresses
from pathlib import Path

KEEP_SECONDS = 7 * 86400
THREAD_CHANGED = 67   # the classifier's exit code for a stale fingerprint
ATTEMPTS = 5
UNKNOWN = 128


def say(text, stream):
    """A full disk must not change the exit status of what is already done."""
    try:
        print(text, file=stream, flush=True)
    except OSError:
        os.dup2(os.open(os.devnull, os.O_WRONLY), stream.fileno())


def fail(text, code=1):
    say(text, sys.stderr)
    sys.exit(code)


class Listed:
    """What was in front of Eric when he decided."""

    def __init__(self, folder):
        self.known = folder / "known"
        self.seen = set((folder / "seen").read_text().split("\n"))
        try:
            self.uuid, self.lastmod = (folder / "revision").read_text().split()
        except (OSError, ValueError):
            self.uuid = None   # then everything that is not in seen may be new

    def of(self, mail, thread):
        """The messages of a thread that are not newer than the list."""
        old = []
        if self.uuid:
            try:
                old = json.loads("\n".join(mail.nm(
                    f"--uuid={self.uuid}", "search", "--exclude=false", "--output=messages",
                    "--format=json", f"{thread} and lastmod:0..{int(self.lastmod)}")))
            except (subprocess.SubprocessError, ValueError):
                pass   # another database
        return self.seen.union(old)

    def keep(self, ids):
        try:
            with self.known.open("a") as file:
                file.write("".join(mid + "\n" for mid in ids))
        except OSError:
            pass   # the next action may refuse what it need not


class Unknown(Exception):
    pass


def split_messages(raw):
    """Same rule as mail_classifier.parse_selected_messages."""
    if not raw.startswith(b"From "):
        return [raw]
    return [chunk for chunk in re.split(rb"(?m)^From [^\r\n]*\r?\n", raw) if chunk.strip()]


def flatten(output):
    """The messages in `notmuch show --format=json`: nested [message, replies] nodes."""
    if isinstance(output, dict):
        return [output]
    return [message for node in output or [] for message in flatten(node)]


def quoted(mid):
    return 'id:"' + mid.replace('"', '""') + '"'


def location(tags):
    return next((name for name in ("trash", "inbox") if name in tags), "archive")


class Mail:
    def __init__(self, notmuch, contract):
        self.notmuch, self.contract = notmuch, contract
        self.changed = False
        self.own = {address.strip().lower() for key in ("user.primary_email", "user.other_email")
                    for line in self.nm("config", "get", key) for address in line.split(";")} - {""}

    def nm(self, *args):
        return subprocess.run([self.notmuch, *args], check=True, capture_output=True,
                              text=True, timeout=20).stdout.split("\n")[:-1]

    def show(self, thread, *options):
        return flatten(json.loads("\n".join(self.nm(
            "show", *options, "--format=json", "--body=false", "--entire-thread=true", thread))))

    def is_own(self, message):
        senders = [address.strip().lower() for _, address in
                   getaddresses([str((message.get("headers") or {}).get("From", ""))])]
        return bool(senders) and all(address in self.own for address in senders)

    def fingerprint(self, thread):
        """Same rule as mail_classifier.thread_inbound_fingerprint."""
        ids = sorted({str(m.get("id", "")) for m in self.show(thread) if not self.is_own(m)})
        return hashlib.sha256(json.dumps(ids, ensure_ascii=False, separators=(",", ":")).encode()).hexdigest()

    def classify(self, args, messages):
        raw = messages[0] if len(messages) == 1 else b"".join(
            b"From aerc Thu Jan  1 00:00:00 1970\n" + m for m in messages)
        done = subprocess.run(["mail-classifier", *args], input=raw, capture_output=True)
        text = done.stderr.decode(errors="replace").strip() or done.stdout.decode(errors="replace").strip()
        self.changed |= done.returncode <= 0
        if done.returncode < 0:
            raise Unknown("mail-classifier was stopped")
        if done.returncode == 75 and not text:
            text = "mail sync kept the mailbox busy for too long, try again"
        return done.returncode, text or f"mail-classifier {args[0]} failed ({done.returncode})"

    def thread_of(self, raw):
        mid = str(message_from_bytes(raw).get("Message-ID", "")).strip().strip("<>")
        threads = self.nm("search", "--exclude=false", "--output=threads", quoted(mid)) if mid else []
        return threads[0] if len(threads) == 1 else None

    def unseen(self, messages, known):
        """Unread mail from others that arrived after Eric's list was made. A tag
        `new` means that the sync has not sorted it yet."""
        return [m for m in messages if m["id"] not in known and not self.is_own(m)
                and ("new" in m["tags"] or {"unread", "inbox"} <= set(m["tags"]))]

    def managed(self, tag, axis):
        if axis == "domain":
            return tag.startswith(self.contract["domainTagPrefix"])
        return tag in ("inbox", "archive", "trash", "unread", self.contract["completedTag"],
                       self.contract["classifiedTag"]) or tag.startswith(self.contract["stateTagPrefix"])

    def retag(self, thread, target):
        """Give each message exactly the tags in target."""
        changes = {}
        for m in self.show(thread, "--exclude=false"):
            now, want = set(m["tags"]), target.get(m["id"], set(m["tags"]))
            if ops := ["+" + tag for tag in sorted(want - now)] + ["-" + tag for tag in sorted(now - want)]:
                changes.setdefault(tuple(ops), []).append(quoted(m["id"]))
        for ops, ids in changes.items():
            for i in range(0, len(ids), 100):
                self.nm("tag", *ops, "--", " OR ".join(ids[i:i + 100]))


def decide(mail, args, axis, raw, listed, remember):
    """Act on one conversation. Returns what it was before, or why nothing was done."""
    for _ in range(ATTEMPTS):
        thread = mail.thread_of(raw)
        if thread is None:
            return None, "this mail is no longer in the mailbox"
        # First the fingerprint: mail that arrives between the two reads then
        # makes the classifier refuse.
        guard = ["--expected-fingerprint", mail.fingerprint(thread)] if axis == "state" else []
        messages = mail.show(thread, "--exclude=false")
        if listed:
            known = listed.of(mail, thread)
            if axis == "state" and (unseen := mail.unseen(messages, known)):
                newest = max(unseen, key=lambda m: m.get("timestamp") or 0)["headers"]
                more = f" and {len(unseen) - 1} more" if len(unseen) > 1 else ""
                return None, (f"new mail in it was not in your list: \"{newest.get('Subject', '')}\" "
                              f"from {newest.get('From', '')}{more}. Nothing was changed")
            listed.keep(m["id"] for m in messages if m["id"] in known)
        row = {"message": raw.decode("latin-1"), "thread": thread,
               "tags": {m["id"]: m["tags"] for m in messages},
               "own": [m["id"] for m in messages if mail.is_own(m)]}
        try:
            remember(row)   # before anything changes, or U could not take it back
        except OSError as error:
            return None, f"cannot keep the earlier state for U: {error.strerror}. Nothing was changed"
        code, text = mail.classify([*args, *guard], [raw])
        if not code:
            return row, text
        if code != THREAD_CHANGED or not guard:
            break
    return None, text


def do(mail, record, args, axis, raw, listed, notice):
    rows, refused = [], Counter()
    conversations = split_messages(raw)

    def remember(*extra):
        if record:
            tmp = record.with_suffix(".tmp")
            tmp.touch(mode=0o600)
            tmp.write_text(json.dumps({"axis": axis, "rows": [*rows, *extra]}))
            tmp.replace(record)
    if record:
        record.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
        for old in record.parent.glob("*.json"):
            if old.stat().st_mtime < time.time() - KEEP_SECONDS:
                old.unlink(missing_ok=True)
    for conversation in conversations:
        try:
            row, text = decide(mail, args, axis, conversation, listed, remember)
        except (subprocess.SubprocessError, ValueError) as error:   # notmuch, not the classifier
            row, text = None, f"could not read the mailbox: {error}. Nothing was changed"
        if row is None:
            refused[text] += 1
        else:
            rows.append(row)
    if record and refused and record.exists():
        if rows:
            try:
                remember()
            except OSError:
                pass   # it also names a conversation that did not change
        else:
            record.unlink()
    why = "; ".join(f"{count} times: {text}" if count > 1 else text for text, count in refused.items())
    if not rows:
        fail(" ".join(why.split()))
    if refused:
        notice(f"{refused.total()} of {len(conversations)} conversations were left as they are. {why}")
    say(f"Recorded {len(rows)} conversation(s).", sys.stdout)
    return 0


def restore_command(contract, row, axis):
    """The verb that brings one conversation back, or None when nothing can. A
    conversation with mail in DONT KNOW must be sorted again."""
    tags = {tag for of_message in row["tags"].values() for tag in of_message}

    def first(prefix, values):
        return next((value for value in values if prefix + value in tags), None)
    if axis == "domain":
        domain = first(contract["domainTagPrefix"], contract["domains"])
        return ["correct", "--domain", domain] if domain else None
    state = first(contract["stateTagPrefix"], [contract["fallbackState"], *contract["states"]])
    if contract["completedTag"] in tags and not state:
        return ["transition", "--outcome", "trash", "--confirm-record-trash"] if "trash" in tags \
            else ["transition", "--outcome", "done"]
    if state in (None, contract["fallbackState"]):
        return ["reopen"]   # teaches nothing about the sender
    # It already sat in this State, so the record guard has nothing to protect.
    return ["correct", "--state", state] + (["--confirm-record-trash"] if state == "junk" else [])


def elsewhere(row, command):
    """Where Proton had messages that the classifier now moves with the others."""
    if command[0] == "reopen" or command[-1] in ("do", "dont-know"):
        target = "inbox"
    else:
        target = "trash" if "--confirm-record-trash" in command else "archive"
    return target, Counter(place for mid, tags in row["tags"].items() if mid not in row["own"]
                           and (place := location(tags)) != target)


def undo(mail, record, notice):
    if not record or not record.exists():
        fail("the earlier state of this conversation was not recorded")
    saved = json.loads(record.read_text())
    axis, groups, limits = saved["axis"], {}, []
    for row in saved["rows"]:
        command = restore_command(mail.contract, row, axis)
        groups.setdefault(tuple(command or ()), []).append(row)
        if command is None:
            limits.append("There was no Domain before. The tag is gone again, but the classifier "
                          "remembers your choice; correct it with Space m d")
        elif axis == "state":
            target, moved = elsewhere(row, command)
            limits += [f"{count} older message(s) were in {place.title()} before. aerc shows them there, "
                       f"but Proton moves whole conversations, so the next syncs bring them to {target.title()}"
                       for place, count in moved.items()]
    for command, rows in groups.items():
        targets = {}
        for row in rows:
            target = targets[row["thread"]] = {}
            for m in mail.show(row["thread"], "--exclude=false"):
                before = row["tags"].get(m["id"], m["tags"])   # mail that came later stays as it is
                target[m["id"]] = {t for t in m["tags"] if not mail.managed(t, axis)} \
                    | {t for t in before if mail.managed(t, axis)}
        if command:
            code, text = mail.classify(list(command), [row["message"].encode("latin-1") for row in rows])
            if code:
                fail(text, code)
        for thread, target in targets.items():
            mail.retag(thread, target)
    record.unlink(missing_ok=True)
    if limits:
        notice(". ".join(dict.fromkeys(limits)) + ".")
    say("Restored.", sys.stdout)
    return 0


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--notmuch", default="notmuch")
    parser.add_argument("--contract", type=Path, required=True)
    parser.add_argument("action", choices=("done", "trash", "state", "domain", "undo"))
    parser.add_argument("value", nargs="?")
    args = parser.parse_args()
    mail = Mail(args.notmuch, json.loads(args.contract.read_text()))
    state_home = Path(os.environ.get("XDG_STATE_HOME") or Path.home() / ".local/state")
    action = os.environ.get("AERC_ACTION", "")
    record = state_home / "aerc" / "undo" / f"{action}.json" if re.fullmatch(r"[\w-]+", action) else None
    folder = Path(os.environ["AERC_ACTION_DIR"]) if os.environ.get("AERC_ACTION_DIR") else None

    def notice(text):
        if folder:
            (folder / "notice").write_text(text)
        else:
            say(text, sys.stderr)
    try:
        if args.action == "undo":
            return undo(mail, record, notice)
        if args.action in ("done", "trash"):
            command, axis = ["transition", "--outcome", args.action], "state"
        else:
            command, axis = ["correct", f"--{args.action}", args.value or ""], args.action
        return do(mail, record, command, axis, sys.stdin.buffer.read(),
                  Listed(folder) if folder else None, notice)
    except (Unknown, OSError, subprocess.SubprocessError, ValueError) as error:
        if not mail.changed:
            raise
        fail(f"it was at least partly done, then: {error}", UNKNOWN)


if __name__ == "__main__":
    sys.exit(main())
