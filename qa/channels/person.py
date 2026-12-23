"""Play the person of a guided rehearsal through the Telegram double.

Run by run.sh for QA_TELEGRAM_LIVE=rehearsal, never in the default run:
person.py DOUBLE_URL INSTRUCTIONS_FILE BEHAVIOUR

willing          does every step; the run passes
no-ban-switch    dismisses the bot instead of switching the ban right off; passes
wrong-account    presses Start in another account; the run must fail
manual-approval  lets the account in as the owner; the run must fail
stop             ends the run while the bot lacks the post right; it must fail
"""

import json
import os
import re
import signal
import sys
import time
from urllib.request import Request, urlopen

# The synthetic IDs of cmd/channels-verify/live.go.
CHANNEL, ACCOUNT = -1009000000017, 9900017
OTHER, OWNER = ACCOUNT + 1, ACCOUNT + 2
BEHAVIOURS = {"willing", "no-ban-switch", "wrong-account", "manual-approval", "stop"}
CHAT = {"id": CHANNEL, "type": "channel", "title": "QA"}


def control(name, body):
    urlopen(Request(f"{double}/control/{name}", json.dumps(body).encode(), method="POST"), timeout=5).close()


def approvals():
    with urlopen(f"{double}/control/calls", timeout=5) as answer:
        return sum(call["method"] == "approveChatJoinRequest" for call in json.load(answer))


def update(kind, content):
    # Above the double's own numbers, which start at 1.
    control("update", {"update_id": time.time_ns() // 1_000_000, kind: {"date": int(time.time()), **content}})


def refuse(status, description, times=-1, **match):
    control("fault", {"status": status, "description": description, "times": times, **match})


def user(account):
    return {"id": account, "is_bot": False, "first_name": "Rehearsal"}


def press_start(account, token):
    text = "/start " + token
    update("message", {"message_id": 1, "from": user(account), "chat": {"id": account, "type": "private"}, "text": text,
                       "entities": [{"offset": 0, "length": 6, "type": "bot_command"}]})


def join(link, by, requested):
    """The account becomes a member, let in by itself, the owner or the bot."""
    control("member", {"chat_id": CHANNEL, "user_id": ACCOUNT, "status": "member"})
    update("chat_member", {"chat": CHAT, "from": user(by), "invite_link": invite(link, requested),
                           "old_chat_member": {"user": user(ACCOUNT), "status": "left"},
                           "new_chat_member": {"user": user(ACCOUNT), "status": "member"}})


def invite(link, requested):
    return {"invite_link": link, "creator": user(OWNER), "creates_join_request": requested,
            "is_primary": False, "is_revoked": False}


def request_join(link):
    # The older of two polls ends like this on Telegram.
    refuse(409, "Conflict: terminated by other getUpdates request", times=3, method="getUpdates")
    before = approvals()
    update("chat_join_request", {"chat": CHAT, "from": user(ACCOUNT), "user_chat_id": ACCOUNT,
                                 "invite_link": invite(link, True)})
    while approvals() == before:
        time.sleep(0.1)
    join(link, OWNER, True)


def rights(post=True, ban=True):
    control("rights", {"status": "administrator", "can_post_messages": post, "can_invite_users": True,
                       "can_restrict_members": ban})


def play(step, link):
    if step.endswith("presses Start") or "presses Start in a new link" in step:
        control("clear", {})  # unblocks the bot
        press_start(OTHER if behaviour == "wrong-account" else ACCOUNT, link.partition("start=")[2])
    elif step == "the second account blocks the bot":
        refuse(403, "Forbidden: bot was blocked by the user", method="sendMessage", chat_id=ACCOUNT)
    elif step == "the second account enters the channel without the bot":
        join(link, ACCOUNT, False)
    elif step == "the second account asks to join through the bot's link":
        join(link, OWNER, True) if behaviour == "manual-approval" else request_join(link)
    elif step == "the owner switches the bot's right to post off":
        rights(post=False)
        if behaviour == "stop":
            time.sleep(5)
            os.kill(run, signal.SIGTERM)
    elif step == "the owner switches the bot's right to post on":
        rights()
    elif step == "the owner switches the bot's right to ban off":
        if behaviour == "no-ban-switch":
            refuse(403, "Forbidden: bot is not a member of the channel chat", chat_id=CHANNEL)
        else:
            refuse(400, "Bad Request: not enough rights to restrict/unrestrict chat member", method="banChatMember")
            rights(ban=False)
    elif step == "the owner gives the bot the right to ban back":
        control("clear", {})
        rights()
    elif step == "the owner makes the channel public":
        control("chat", {"chat_id": CHANNEL, "username": "qa_rehearsal"})
    elif step == "the owner makes the channel private again":
        control("chat", {"chat_id": CHANNEL, "username": ""})
    else:
        raise ValueError(f"unknown step: {step}")


def follow(instructions):
    done = 0
    while True:
        time.sleep(0.5)
        try:
            with open(instructions, encoding="utf-8") as source:
                text = source.read()
        except FileNotFoundError:
            continue  # the guided part has not begun
        step = re.match(r"Step (\d+): (.+)\.\n", text)
        if step and int(step[1]) > done:
            done = int(step[1])
            print(f"step {done}: {step[2]}", flush=True)
            link = re.search(r"https://t\.me/\S+", text)
            play(step[2], link[0] if link else "")


run = os.getppid()  # run.sh; read once, a later parent would be another process
double, path, behaviour = sys.argv[1:]
try:
    if behaviour not in BEHAVIOURS:
        raise ValueError(f"QA_TELEGRAM_PERSON must be one of {', '.join(sorted(BEHAVIOURS))}")
    follow(path)
except Exception:
    os.kill(run, signal.SIGTERM)  # or the run would wait for this step
    raise
