# User guide

ArbAnalytics compares the prices of one currency at several trading venues and shows where buying at one and selling at another would leave a profit after fees. This page is for people who use the web page, the Telegram bot or an API key.

Three things to know first:

- **It only informs.** It does not trade, holds no money and never asks for keys of an exchange.
- **An estimate is not a promise.** A signal says what the order books allowed at one moment. Prices move, and an order may be filled at another price.
- **Today all prices are generated.** No venue has been [admitted](../market-admission.md) yet, so the signals show how the system works and not the real market.

## Get access

You need an invitation link from an admin.

1. Open the link. It works once and only for a limited time.
2. Choose a username (3 to 32 letters, digits, dots, underscores or hyphens) and a password of at least 12 characters.
3. Log in.

A login lasts 12 hours. There is no way to reset or change a password. If you lose it, ask an admin for a new invitation and choose another username.

What you may do depends on your grants, which an admin gives:

| Grant | Allows |
| --- | --- |
| none | Web page: signals, history |
| `api` | API keys for your own programs |
| `bot` | Personal alerts in Telegram |
| `channel` | The private Telegram channel |

## Watch signals

The page **Signals** shows the opportunities of one view that are valid now. A view is a preset and a size:

- The **preset** is a set of cost assumptions. The page names the source of its fees and the day of the last review.
- The **size** is the amount you would spend, in the quote currency.

Your choice is saved with your account. API keys use it as well when they name no view.

| Column | Meaning |
| --- | --- |
| Asset | What is bought and sold |
| Buy on, Sell on | The two venues |
| Net profit | What would remain after fees and the fixed costs of the preset |
| Return | Net profit as a percentage of the purchase cost |
| Expires in | Time until the signal is no longer valid, unless a newer price extends it |
| Status | `Active`, or `Out of date` while the connection is lost |

Click a column title to sort. The fields above the table filter by asset, venue, minimum profit and minimum return. **Details** shows both sides of the trade: best price, filled quantity, fee and the age of the order book.

A signal lives for seconds. It disappears when the profit is gone or when a price becomes too old. An empty table with the status `Live` therefore means that there is no opportunity now, and not that something is broken.

When the system is busy, a signal can end although the opportunity goes on, and return at once as a new signal. History then shows the end with the reason "market data became too old".

If the page says `Connection lost. Reconnecting`, do not use the rows below. The page reconnects by itself.

## Look back

**History** lists when signals opened, changed and ended, newest first. Filter by preset, size, asset and time. It keeps the opening, the end and the important changes of a signal, and not every small one. It goes back 7 days, see [Retention](../reference/limits.md#retention).

| Reason of a withdrawal | Meaning |
| --- | --- |
| no longer profitable | The price difference is gone |
| market data became too old | A venue sent nothing new in time |
| market data was interrupted | Messages of a venue were lost or invalid |
| market unavailable | The calculation moved to another process |
| preset changed | Reserved. The system does not send it today |

## Get alerts in Telegram

You need the grant `bot`.

**Link your account.** On the page **Telegram** press **Link Telegram**, open the link in the Telegram account that should get the alerts, and press **Start**. The bot answers `Linked to ArbAnalytics user …`. The link works once, for 10 minutes. Do not pass it on: whoever opens it first is linked to your account.

**Create a rule.** On the page **Rules** press **New rule**:

| Field | Meaning |
| --- | --- |
| Preset, size | The view that the rule watches |
| Alert on | Net profit or return |
| At least | Value from which you want an alert |
| Alert again after falling below | The value must fall below this level before the same signal can alert again. Empty: the same value as above. A lower level avoids repeated alerts when a value swings around the limit |
| Seconds between alerts of one route | At least 60, at most 86400. A route is one asset with its buying and selling venue |
| Assets, Venues | Nothing selected means all. Select no venue or at least two |

You may have 20 rules. A new or changed rule works within about 2 seconds. A rule marked `Invalid` never matches, because its preset or size is no longer offered. Edit or delete it.

**Read an alert.** It names the asset, both venues, the view, profit and return, and the time until which it is valid. The link opens the signal on the web page. When it has already ended, the page says so. `ref D…` is the number of the alert in your log.

**The same opportunity can alert twice.** If its signal ends and returns as a new one, the rule alerts again, but not before the time in "Seconds between alerts of one route" has passed.

**See what happened to an alert.** The list **Your alerts** on the page Telegram shows each one:

| Outcome | Meaning |
| --- | --- |
| Waiting, Sending, Retrying | On its way |
| Sent | Telegram confirmed it |
| Unknown | Telegram's answer was lost. The alert may have arrived. It is not sent again, so that you never get it twice |
| Failed | Telegram refused it, for example because you blocked the bot |
| Expired | When its turn came, the signal was not valid for long enough any more |
| Superseded | Before it was sent, the signal ended, its value fell below the level of "Alert again after falling below", or the rule was changed, switched off or deleted |
| Revoked | The grant, the link or the channel was removed |
| Suppressed | The rule had already alerted for this route within its interval |

**If you blocked the bot,** no alert arrives. Open the bot in Telegram and press Start.

**Unlink** ends the alerts. It also ends your membership in the channel.

## Join the private channel

You need the grant `channel` and a linked account. Press **Ask to join**, open the link that appears from the linked account and send the request. It is approved automatically. Another Telegram account cannot use the link. When the grant ends, the bot removes you from the channel.

## Use the API

You need the grant `api`. On the page **API keys** give the key a name and choose its scopes:

| Scope | Allows |
| --- | --- |
| `read` | Signals, history, presets, markets, your settings |
| `settings` | Change the saved view and your rules, read your alerts |

Copy the key at once: it is shown only this one time. **Replace** creates a new key and ends the old one. **Revoke** ends a key, and programs that use it stop within seconds. You can have 10 active keys.

[Integrating with the API](../api/README.md) has runnable examples, [the contract](../contracts/v1/README.md) every detail. Never put a key into a web address or a public file.

## For admins

The page **Admin** has these parts:

| Part | Use |
| --- | --- |
| Invitations | Create a link with a role and grants, valid for 1 or 7 days. It is shown once |
| Users | Give and remove grants, unlink Telegram, disable an account |
| Shared rules | Rules whose alerts go to the private channel |
| Channel | Connect the channel, see the state of the bot and of the members |
| Deliveries | Every alert, with its recipient and outcome |

- Removing a grant works at once. Removing `api` ends all keys of the user, removing `channel` ends the membership. Giving the grant back does not restore them.
- **Disabling an account is final.** It ends all sessions, keys and memberships, and no function enables it again.
- The last active admin cannot be disabled.
- To connect a channel, make the bot an administrator of a private channel that may post messages, add members and ban members. Then enter the chat ID, which starts with `-100`. [Runbooks](../operations/runbooks.md#telegram-the-bot-lost-its-rights-in-the-channel) helps when the bot's rights are not confirmed.
- A channel can be changed only after all its members were removed, see [Change the channel](../operations/runbooks.md#telegram-change-the-channel).
