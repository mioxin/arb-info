package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	tgbot "github.com/go-telegram/bot"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/notify/telegram"
	"github.com/mioxin/arb-info/internal/qaproc"
)

const (
	// personWithin bounds one step of the person; bindWithin one that needs a
	// binding link, which lives as long.
	personWithin = 30 * time.Minute
	bindWithin   = 10 * time.Minute
	// askEvery is the period of the checks that may call Telegram.
	askEvery    = 2 * time.Second
	countWithin = 15 * time.Second
	// rightsWithin bounds the notifier's own rights check, every minute.
	rightsWithin = 90 * time.Second
	// retriedWithin bounds a removal after the bot got its rights back: that
	// check, then the retry.
	retriedWithin = 3 * time.Minute

	// What the person reads. The labels are those of the Android, iOS and
	// Desktop apps; where they differ, the text names each.
	asSecond    = "In Telegram, switch to the SECOND account."
	asOwner     = "In Telegram, switch to the OWNER account."
	openChannel = "Open the test channel's settings: tap its name at the top, then the pencil, \"Edit\" or \"Manage Channel\" if there is one."
	openAdmins  = "Open \"Administrators\"."
	openBot     = "Tap the bot in the list."
	openType    = "Open \"Channel Type\"."
	postRight   = "the right to post: \"Post Messages\"; if you do not see it, unfold \"Manage Messages\""
	inviteRight = "the right to invite: \"Add Subscribers\", \"Add Users\" or \"Invite Users via Link\""
	banRight    = "the right to ban: \"Ban Users\""
	save        = "Save (the check mark, \"Done\" or \"Save\")."
	notInTheWeb = "\nDo this on a phone or in the desktop app. The web version does not show \"Ban Users\" and switches it off when it saves."
	oldChannel  = "\nAn app may remember the channel from before, say \"This channel is private\" and do nothing. Then remove that channel from the chat list and open the link again, or use another app."

	restorePrefix = "RESTORE IN TELEGRAM: "
	removeSecond  = "As the OWNER, remove the second account from the channel's subscribers if it is there, and from \"Removed Users\" if it is listed there."
	giveRights    = "As the OWNER, on a phone or in the desktop app and not in the web version, make the bot an administrator of the channel that may post, invite users and ban users. " + removeSecond
	unblockBot    = "As the SECOND account, unblock the bot (\"Restart\" or \"Unblock\" in its chat)."
	makePrivate   = "As the OWNER, make the channel private (\"Channel Type\")."
)

// guide is the guided part of the live run. A person with a phone holds two
// accounts: the channel's owner and the second account, which is the test
// account. The harness sees by itself when a step is done.
type guide struct {
	*harness
	live *liveEnv
	bot  *telegram.Client
	raw  *tgbot.Bot // its errors may carry the token
	me   telegram.Me
	user user // the platform user of the second account

	// Two notifiers run, each behind its tap; harness.notifier leads first.
	first, second *tap
	standby       *qaproc.Process

	asked    int
	joinLink string // the bot's join link while it may still be open
	restore  string // what the person has to put back if the run stops now
}

// guided takes the person through every step; the first failure ends it.
func (h *harness) guided(ctx context.Context, bot *telegram.Client, live *liveEnv) (observed string, err error) {
	g := &guide{harness: h, live: live, bot: bot}
	if g.raw, err = libraryBot(live.token, live.apiURL); err != nil {
		return "", errors.New("the client of the test bot could not be built")
	}
	if g.me, err = bot.GetMe(ctx); err != nil {
		return "", err
	}
	if g.user, err = h.member(ctx, "guided", access.RoleMember, access.GrantBot); err != nil {
		return "", err
	}
	defer func() {
		err = errors.Join(err, g.leave(context.WithoutCancel(ctx)))
		err = errors.Join(err, g.end(err != nil))
	}()
	say("the person's instructions are in " + live.instructions)
	// The rights come last: how Telegram refuses the bot is the least certain
	// part, and a failure there costs none of the other results.
	steps := []func(context.Context) (string, error){
		g.startPair, g.linked, g.losesLeader, g.blocks, g.entersUntracked, g.joins, g.mayNotPost, g.mayNotBan,
	}
	if live.public {
		steps = append(steps, g.goesPublic)
	}
	var seen []string
	for _, step := range steps {
		s, err := step(ctx)
		if err != nil {
			return strings.Join(seen, "; "), err
		}
		seen = append(seen, s)
	}
	conflicts, err := h.pollConflicts()
	return strings.Join(append(seen, conflicts), "; "), err
}

// end tells the person how to leave Telegram, also on stdout. After a failure
// run.sh keeps this text; it holds no link.
func (g *guide) end(failed bool) error {
	text := "The run has ended. There is nothing to do in Telegram."
	if failed && g.restore != "" {
		text = restorePrefix + g.restore
	}
	say(text)
	return g.instruct(text)
}

// leave ends the notifiers, so that nothing acts any more, closes an open
// join link and lifts a ban an interrupted removal has left on the second
// account.
func (g *guide) leave(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	g.notifier.Stop()
	g.standby.Stop()
	for _, t := range []*tap{g.first, g.second} {
		if t != nil {
			t.Close()
		}
	}
	if g.joinLink != "" {
		_ = g.bot.RevokeLink(ctx, g.live.channel, g.joinLink) // it only creates requests, for a day at most
	}
	m, err := g.bot.GetChatMember(ctx, g.live.channel, g.live.account)
	switch {
	case err == nil && m.Status == telegram.StatusKicked:
		err = g.bot.Unban(ctx, g.live.channel, g.live.account)
	case err != nil && telegram.AsError(err).Kind == telegram.Rejected:
		return nil // the bot has never seen the account
	}
	if err == nil {
		return nil
	}
	if !strings.Contains(g.restore, removeSecond) {
		g.restore = strings.TrimSpace(g.restore + " " + removeSecond)
	}
	return fmt.Errorf("a ban of the second account could not be ruled out: %w", err)
}

// --- the person

// say writes a line to stdout, for whoever relays the steps, and to the log.
// It must hold no link and no secret.
func say(line string) {
	fmt.Println(line)
	log.Print(line)
}

// instruct replaces the person's instruction. The rename keeps a reader from
// seeing half of it.
func (g *guide) instruct(text string) error {
	next := g.live.instructions + ".next"
	if err := os.WriteFile(next, []byte(text+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(next, g.live.instructions)
}

// actions numbers what the person has to do, one action a line.
func actions(lines ...string) string {
	for i, line := range lines {
		lines[i] = fmt.Sprintf("%d) %s", i+1, line)
	}
	return strings.Join(lines, "\n")
}

// person asks for one step and waits until done sees it. What names the step
// on stdout and in the first line of the instruction.
func (g *guide) person(ctx context.Context, within time.Duration, what, instruction string, done func() error) error {
	g.asked++
	if err := g.instruct(fmt.Sprintf("Step %d: %s.\n%s", g.asked, what, instruction)); err != nil {
		return err
	}
	say(fmt.Sprintf("WAIT %d: %s", g.asked, what))
	err := pollUntil(ctx, within, askEvery, fmt.Sprintf("step %d, %s", g.asked, what), done)
	if err != nil {
		return err
	}
	say(fmt.Sprintf("DONE %d", g.asked))
	return g.instruct("Nothing to do now. Wait for the next step.")
}

// --- Telegram's view

// expectedMembers refuses a channel with anyone but its owner, the bot and
// the test account: the notifier removes whoever joins. Telegram's count
// includes the bot: seen in the live run, not in its documentation.
func expectedMembers(ctx context.Context, bot *telegram.Client, live *liveEnv) error {
	raw, err := libraryBot(live.token, live.apiURL)
	if err != nil {
		return errors.New("the client of the test bot could not be built")
	}
	// Repeated, so that one network fault does not end the run.
	var n int
	err = pollUntil(ctx, countWithin, askEvery, "the members of the test channel are counted", func() (err error) {
		if n, err = raw.GetChatMemberCount(ctx, &tgbot.GetChatMemberCountParams{ChatID: live.channel}); err != nil {
			return errors.New("the call failed") // its own text may carry the token
		}
		return nil
	})
	if err != nil {
		return err
	}
	m, err := bot.GetChatMember(ctx, live.channel, live.account)
	if err != nil && telegram.AsError(err).Kind != telegram.Rejected { // an account the bot has never seen
		return err
	}
	expected := 2
	switch m.Status {
	case telegram.StatusCreator, telegram.StatusAdministrator:
		return errors.New("the test account must be an ordinary one, not an administrator of the channel")
	case telegram.StatusMember, telegram.StatusRestricted:
		expected++
	}
	say(fmt.Sprintf("the test channel has %d members by Telegram's count, at most %d are expected", n, expected))
	if n > expected {
		return fmt.Errorf("the test channel has %d members, want at most %d: its owner, the bot and the test account", n, expected)
	}
	return nil
}

// botMember is the bot's own status and rights. Out of the channel it may
// not ask, and then it has none.
func (g *guide) botMember(ctx context.Context) (telegram.Member, error) {
	m, err := g.bot.GetChatMember(ctx, g.live.channel, g.me.ID)
	if err != nil && telegram.AsError(err).Kind == telegram.Forbidden {
		return telegram.Member{Status: telegram.StatusLeft}, nil
	}
	return m, err
}

// secondIs waits until the second account has a status in the channel.
func (g *guide) secondIs(ctx context.Context, status string) error {
	return pollUntil(ctx, alertWithin, askEvery, "Telegram confirms the second account's status", func() error {
		m, err := g.bot.GetChatMember(ctx, g.live.channel, g.live.account)
		if err == nil && m.Status != status {
			err = fmt.Errorf("it is %s, want %s", m.Status, status)
		}
		return err
	})
}

// accepted counts the notifiers' calls of a method since a time that Telegram
// accepted. Either may lead: the lock can move during a long wait.
func (g *guide) accepted(method string, since time.Time) (n int) {
	for _, t := range []*tap{g.first, g.second} {
		n += t.count(func(c tapCall) bool {
			return c.method == method && c.status == http.StatusOK && c.at.After(since)
		})
	}
	return n
}

// --- alerts

// patiently repeats a call while the API's limit on a user's changes refuses
// it: one user does here what several do in the other scenarios.
func patiently(ctx context.Context, what string, call func() error) error {
	var err error
	waited := pollUntil(ctx, 2*time.Minute, askEvery, what, func() error {
		if err = call(); err != nil && strings.Contains(err.Error(), "status 429") {
			return err
		}
		return nil
	})
	if waited != nil {
		return waited
	}
	return err
}

func (g *guide) newRule(ctx context.Context, u user) (id string, err error) {
	err = patiently(ctx, "a rule is created", func() (err error) {
		id, err = g.rule(ctx, u, feeLow, below)
		return err
	})
	return id, err
}

// alert has a new rule of the user alert once and returns the alert in its
// final state. The rule is deleted, so nothing alerts later.
func (g *guide) alert(ctx context.Context, u user) (d delivery, err error) {
	id, err := g.newRule(ctx, u)
	if err != nil {
		return d, err
	}
	err = waitUntil(ctx, 2*alertWithin, "the alert is settled", func() error {
		all, err := g.deliveries(ctx, u)
		if err != nil {
			return err
		}
		of := ofRule(all, id)
		if len(of) != 1 {
			return fmt.Errorf("%d deliveries", len(of))
		}
		switch d = of[0]; d.State {
		case "pending", "sending", "retry_wait":
			return fmt.Errorf("D%d is %s", d.ID, d.State)
		}
		return nil
	})
	if err != nil {
		return d, err
	}
	return d, g.forgetRules(ctx, u)
}

func (g *guide) forgetRules(ctx context.Context, u user) error {
	return patiently(ctx, "the rules are deleted", func() error { return g.deleteRules(ctx, u) })
}

// alertIs is alert with the state it must end in.
func (g *guide) alertIs(ctx context.Context, u user, state string) (delivery, error) {
	d, err := g.alert(ctx, u)
	if err == nil && d.State != state {
		err = fmt.Errorf("D%d is %s, want %s", d.ID, d.State, state)
	}
	return d, err
}

// carried counts the calls with an alert that passed either tap: all of
// them, and those Telegram accepted.
func (g *guide) carried(id int64) (calls, accepted int) {
	ref := fmt.Sprintf("D%d", id)
	for _, t := range []*tap{g.first, g.second} {
		calls += t.count(func(c tapCall) bool { return c.ref == ref })
		accepted += t.count(func(c tapCall) bool { return c.ref == ref && c.status == http.StatusOK })
	}
	return calls, accepted
}

// noChannelAlert checks that a channel alert ends without a call.
func (g *guide) noChannelAlert(ctx context.Context) (int64, error) {
	d, err := g.alertIs(ctx, g.admin, "revoked")
	if err != nil {
		return 0, err
	}
	if calls, _ := g.carried(d.ID); calls != 0 {
		return 0, fmt.Errorf("D%d was sent %d times to a channel without confirmed rights", d.ID, calls)
	}
	return d.ID, nil
}

// rightsAre waits until the admin's page shows the rights as confirmed, or
// the problem.
func (g *guide) rightsAre(ctx context.Context, problem string) error {
	return waitUntil(ctx, rightsWithin, "the admin sees the bot's rights", func() error { return g.pageShows(ctx, problem) })
}

func (g *guide) pageShows(ctx context.Context, problem string) error {
	page, err := g.channelPage(ctx)
	if err == nil && (page.RightsOK != (problem == "") || !strings.Contains(page.RightsError, problem)) {
		err = fmt.Errorf("rights_ok=%t, error %q; want error %q", page.RightsOK, page.RightsError, problem)
	}
	return err
}

// --- the steps

// startPair replaces the live notifier with two for the same bot, and has a
// test account that is still in the channel removed, because it has to join.
func (g *guide) startPair(ctx context.Context) (string, error) {
	g.notifier.Stop()
	var err error
	if g.first, err = newTap(g.live.apiURL); err != nil {
		return "", err
	}
	if g.notifier, err = g.startNotifierOf(ctx, g.live.tokenFile, g.first.url); err != nil {
		return "", err
	}
	if err := hasRole(ctx, g.notifier, "leader"); err != nil {
		return "", err
	}
	if g.second, err = newTap(g.live.apiURL); err != nil {
		return "", err
	}
	if g.standby, err = g.startNotifierOf(ctx, g.live.tokenFile, g.second.url); err != nil {
		return "", err
	}
	if err := hasRole(ctx, g.standby, "standby"); err != nil {
		return "", err
	}
	m, err := g.bot.GetChatMember(ctx, g.live.channel, g.live.account)
	switch {
	case err != nil && telegram.AsError(err).Kind != telegram.Rejected:
		return "", err
	case m.InChat():
		return "two notifiers run; the second account was still a member and was removed", g.removeLive(ctx, g.bot, g.live)
	case m.Status == telegram.StatusKicked:
		return "two notifiers run; an old ban of the second account was lifted", g.bot.Unban(ctx, g.live.channel, g.live.account)
	}
	return "two notifiers run", nil
}

// bind has the second account open a binding link; a link that expired is
// replaced twice. Before is what the person does first.
func (g *guide) bind(ctx context.Context, what string, before ...string) error {
	var err error
	for range 3 {
		var token string
		if token, err = g.bindingToken(ctx, g.user); err != nil {
			return err
		}
		// The stand's API names the double's bot, so only its token is used.
		do := append([]string{asSecond}, before...)
		err = g.person(ctx, bindWithin, what, actions(append(do,
			"Open this link: https://t.me/"+g.me.Username+"?start="+token,
			"Press \"Start\" at the bottom of the chat.")...)+
			"\nIf the link or the button does nothing, send the bot this message instead: /start "+token+
			"\nThe link works once and for 10 minutes; after that a new one appears here. Do not open it as the owner: the run would fail.",
			func() error { return g.bindingIs(ctx, g.user, "active") })
		if err == nil || ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return err
	}
	b, err := g.binding(ctx, g.user)
	if err == nil && b.Account != g.live.account {
		err = errors.New("another account than TELEGRAM_TEST_ACCOUNT_ID used the binding link")
	}
	return err
}

func (g *guide) linked(ctx context.Context) (string, error) {
	err := g.bind(ctx, "the second account opens the binding link and presses Start")
	if err != nil {
		return "", err
	}
	g.user.chat = g.live.account
	d, err := g.alertIs(ctx, g.user, "sent")
	if err != nil {
		return "", err
	}
	var message int64
	err = g.db.QueryRow(ctx, `SELECT telegram_message_id FROM arb.notify_deliveries WHERE delivery_id = $1`, d.ID).Scan(&message)
	return fmt.Sprintf("the second account is linked and got D%d as message %d", d.ID, message), err
}

// losesLeader freezes the leader with alerts due and resumes it while the new
// leader has more. Telegram ends the older of two polls with 409; the steps
// that follow show that updates still arrive.
func (g *guide) losesLeader(ctx context.Context) (string, error) {
	due := func(t *tap) ([]string, error) {
		since := time.Now()
		var rules []string
		for range 4 {
			id, err := g.newRule(ctx, g.user)
			if err != nil {
				return nil, err
			}
			rules = append(rules, id)
		}
		return rules, waitUntil(ctx, 2*alertWithin, "the leader sends", func() error {
			if t.sends(since) == 0 {
				return errors.New("no call yet")
			}
			return nil
		})
	}
	was, err := status(ctx, g.standby)
	if err != nil {
		return "", err
	}
	rules, err := due(g.first)
	if err != nil {
		return "", err
	}
	if err := g.notifier.Signal(syscall.SIGSTOP); err != nil {
		return "", err
	}
	frozen := time.Now()
	defer func() { _ = g.notifier.Signal(syscall.SIGCONT) }() // or Stop would have to kill it
	took, err := takesOver(ctx, g.standby, was, frozen, leadsAfterFreeze)
	if err != nil {
		return "", err
	}
	more, err := due(g.second)
	if err != nil {
		return "", err
	}
	resumed := time.Now()
	if err := g.notifier.Signal(syscall.SIGCONT); err != nil {
		return "", err
	}
	if err := hasRole(ctx, g.notifier, "standby"); err != nil {
		return "", err
	}
	states, err := g.settled(ctx, g.user, append(rules, more...))
	if err != nil {
		return "", err
	}
	old, present := g.first.sends(resumed), g.second.sends(resumed)
	if old != 0 || present == 0 {
		return "", fmt.Errorf("after the resumption the old leader sent %d times and the new one %d times, want none and some", old, present)
	}
	all, err := g.deliveries(ctx, g.user)
	if err != nil {
		return "", err
	}
	for _, d := range all {
		if _, n := g.carried(d.ID); n > 1 || n == 0 && d.State == "sent" {
			return "", fmt.Errorf("D%d is %s with %d messages", d.ID, d.State, n)
		}
	}
	if err := g.forgetRules(ctx, g.user); err != nil {
		return "", err
	}
	return fmt.Sprintf("failover: %s; %d alerts due: %s, none twice, no send by the resumed process", took, len(rules)+len(more), states),
		errors.Join(hasRole(ctx, g.standby, "leader"), hasRole(ctx, g.notifier, "standby"))
}

func (g *guide) joins(ctx context.Context) (string, error) {
	if err := g.setGrant(ctx, g.user, access.GrantChannel, true); err != nil {
		return "", err
	}
	err := patiently(ctx, "the join is requested", func() (err error) {
		g.joinLink, err = g.requestJoin(ctx, g.user)
		return err
	})
	if err != nil {
		return "", err
	}
	g.restore = removeSecond
	asked := time.Now()
	err = g.person(ctx, personWithin, "the second account asks to join through the bot's link",
		actions(asSecond, "Open this link: "+g.joinLink, "Tap \"Request to Join\" or \"Request to Join Channel\".")+
			oldChannel+
			"\nThe bot approves the request. If the owner account shows it, leave it alone: approved or added by hand, the run fails.",
		func() error {
			_, err := g.accountMembership(ctx, g.live.account, "member", time.Second)
			return err
		})
	if err != nil {
		return "", err
	}
	// The notifier also records a member whom somebody else let in.
	if g.accepted(approve, asked) == 0 {
		return "", errors.New("the second account is a member, but not by the bot's approval: somebody else let it in")
	}
	return "the bot approved the join request", g.secondIs(ctx, telegram.StatusMember)
}

func (g *guide) mayNotPost(ctx context.Context) (string, error) {
	g.restore = giveRights
	err := g.person(ctx, personWithin, "the owner switches the bot's right to post off",
		actions(asOwner, openChannel, openAdmins, openBot, "Switch off "+postRight+". Change nothing else.", save)+notInTheWeb,
		func() error {
			m, err := g.botMember(ctx)
			if err == nil && (m.Status != telegram.StatusAdministrator || m.CanPostMessages) {
				err = fmt.Errorf("the bot is %s with the post right %t, want an administrator without it", m.Status, m.CanPostMessages)
			}
			return err
		})
	if err != nil {
		return "", err
	}
	if err := g.rightsAre(ctx, "administrator rights to post messages"); err != nil {
		return "", err
	}
	id, err := g.noChannelAlert(ctx)
	if err != nil {
		return "", err
	}
	err = g.person(ctx, personWithin, "the owner switches the bot's right to post on", switchAllOn(openBot),
		func() error { return g.mayAll(ctx) })
	if err != nil {
		return "", err
	}
	if err := g.rightsAre(ctx, ""); err != nil {
		return "", err
	}
	d, err := g.alertIs(ctx, g.admin, "sent")
	return fmt.Sprintf("without the post right the admin saw the reason and D%d was revoked without a call; with it D%d was sent to the channel", id, d.ID), err
}

// switchAllOn is the instruction to leave the bot with every right it needs;
// choose is how to get to the bot in the list of administrators.
func switchAllOn(choose string) string {
	const on = "Make sure that this is on: "
	return actions(asOwner, openChannel, openAdmins, choose, on+postRight+".", on+inviteRight+".", on+banRight+".", save) + notInTheWeb
}

// mayAll checks that the bot has every right it needs.
func (g *guide) mayAll(ctx context.Context) error {
	m, err := g.botMember(ctx)
	if err == nil && !(m.CanPostMessages && m.CanInviteUsers && m.CanRestrictMembers) {
		err = fmt.Errorf("the bot is %s with the rights to post %t, invite %t, ban %t", m.Status, m.CanPostMessages, m.CanInviteUsers, m.CanRestrictMembers)
	}
	return err
}

// mayNotBan has a removal fail for a missing right and complete once the
// right is back. Older clients have no switch for it in a channel; without
// the bot among the administrators the removal fails as well.
func (g *guide) mayNotBan(ctx context.Context) (string, error) {
	var bot telegram.Member
	err := g.person(ctx, personWithin, "the owner switches the bot's right to ban off",
		actions(asOwner, openChannel, openAdmins, openBot, "Switch off "+banRight+". Change nothing else.", save)+
			notInTheWeb+
			"\nOnly if your phone or desktop app has no such switch: tap \"Dismiss Admin\" there instead of 5) and 6).",
		func() (err error) {
			bot, err = g.botMember(ctx)
			if err == nil && bot.CanRestrictMembers {
				err = fmt.Errorf("the bot is %s and may ban", bot.Status)
			}
			return err
		})
	if err != nil {
		return "", err
	}
	if err := g.setGrant(ctx, g.user, access.GrantChannel, false); err != nil {
		return "", err
	}
	failed, err := g.accountMembership(ctx, g.live.account, "revoke_failed", alertWithin)
	if err != nil {
		return "", err
	}
	if !namesRights(failed.LastError) {
		return "", fmt.Errorf("the admin sees %q as the reason of the failed removal", failed.LastError)
	}
	refused := time.Now()
	choose := openBot
	if bot.Status != telegram.StatusAdministrator {
		choose = "Tap \"Add Admin\" or \"Add Administrator\" and choose the bot."
	}
	err = g.person(ctx, personWithin, "the owner gives the bot the right to ban back", switchAllOn(choose),
		func() error { return g.mayAll(ctx) })
	if err != nil {
		return "", err
	}
	back := time.Now()
	if _, err := g.accountMembership(ctx, g.live.account, "removed", retriedWithin); err != nil {
		return "", err
	}
	took := time.Since(back).Round(time.Second)
	if err := g.secondIs(ctx, telegram.StatusLeft); err != nil {
		return "", err
	}
	g.restore = ""
	// An account that left by itself would look the same.
	if g.accepted(ban, refused) == 0 {
		return "", errors.New("the second account is out, but the bot did not ban it: it left by itself or somebody else removed it")
	}
	if g.accepted("revokeChatInviteLink", time.Time{}) == 0 {
		return "", errors.New("the join link was not revoked")
	}
	g.joinLink = ""
	if err := g.rightsAre(ctx, ""); err != nil {
		return "", err
	}
	d, err := g.alertIs(ctx, g.admin, "sent")
	return fmt.Sprintf("without the ban right (bot %s) the removal was revoke_failed (%s); removed %s after the rights returned, not banned, its link revoked; D%d sent to the channel",
		bot.Status, failed.LastError, took, d.ID), err
}

// namesRights reports whether the reason of a failed call is a missing right
// or a missing seat in the channel.
func namesRights(reason string) bool {
	reason = strings.ToLower(reason)
	for _, s := range []string{"rights", "admin", "not a member", "kicked"} {
		if strings.Contains(reason, s) {
			return true
		}
	}
	return false
}

// entersUntracked has the second account join past the bot, by an ordinary
// link for one person.
func (g *guide) entersUntracked(ctx context.Context) (string, error) {
	link, err := g.raw.CreateChatInviteLink(ctx, &tgbot.CreateChatInviteLinkParams{
		ChatID: g.live.channel, MemberLimit: 1, ExpireDate: int(time.Now().Add(personWithin).Unix())})
	if err != nil || link.InviteLink == "" {
		return "", errors.New("the ordinary invite link could not be created")
	}
	// Unlike the join link this one never reaches the database.
	if err := g.secret("invite-link", link.InviteLink); err != nil {
		return "", err
	}
	g.restore = removeSecond
	err = g.person(ctx, personWithin, "the second account enters the channel without the bot",
		actions(asSecond, "Open this link: "+link.InviteLink, "Tap \"Join Channel\" or \"Join\", once.")+
			oldChannel+
			"\nIf that does not help either: as the OWNER, open the channel's \"Subscribers\", tap \"Add Subscribers\" (\"Add Members\", \"Add Users\") and add the second account, once."+
			"\nThe bot removes the account at once. That is the test; do not enter again.",
		func() error {
			// More than one when the person joined again after all.
			n, err := g.untrackedRemovals(ctx, g.live.account)
			if err == nil && n == 0 {
				err = errors.New("no removal is audited")
			}
			return err
		})
	_ = g.bot.RevokeLink(context.WithoutCancel(ctx), g.live.channel, link.InviteLink) // it expires anyway
	if err != nil {
		return "", err
	}
	if err := g.secondIs(ctx, telegram.StatusLeft); err != nil {
		return "", err
	}
	g.restore = ""
	return "the second account entered without the bot, was removed as an untracked member and audited", nil
}

// blocks sends alerts until one meets the block, then links the account
// again, which leaves the bot unblocked.
func (g *guide) blocks(ctx context.Context) (string, error) {
	g.restore = unblockBot
	var last delivery
	err := g.person(ctx, personWithin, "the second account blocks the bot",
		actions(asSecond, "Open the chat with the bot.", "Tap the bot's name at the top.",
			"Tap \"Block bot\", \"Stop Bot\" or \"Stop and block bot\"; it may be in the menu with the three dots.")+
			"\nUntil then an alert arrives about every 30 seconds.",
		func() (err error) {
			if last, err = g.alert(ctx, g.user); err != nil || last.State == "failed" {
				return err
			}
			if err := sleepUntil(ctx, time.Now().Add(30*time.Second)); err != nil {
				return err
			}
			return fmt.Errorf("D%d is still %s", last.ID, last.State)
		})
	if err != nil {
		return "", err
	}
	if err := g.bindingIs(ctx, g.user, "blocked"); err != nil {
		return "", err
	}
	err = g.bind(ctx, "the second account unblocks the bot and presses Start in a new link",
		"Open the chat with the bot.", "Tap \"Restart\", \"Restart Bot\" or \"Unblock\" at the bottom.")
	if err != nil {
		return "", err
	}
	g.restore = ""
	d, err := g.alertIs(ctx, g.user, "sent")
	return fmt.Sprintf("the bot was blocked: D%d failed, the binding became blocked; the new leader linked the account again and D%d was sent", last.ID, d.ID), err
}

func (g *guide) goesPublic(ctx context.Context) (string, error) {
	g.restore = makePrivate
	err := g.person(ctx, personWithin, "the owner makes the channel public",
		actions(asOwner, openChannel, openType, "Choose \"Public Channel\" or \"Public\".",
			"Type any free, long name for the link. Tell it to nobody.", save),
		func() error { return g.pageShows(ctx, "public channel") })
	if err != nil {
		return "", err
	}
	id, err := g.noChannelAlert(ctx)
	if err != nil {
		return "", err
	}
	err = g.person(ctx, personWithin, "the owner makes the channel private again",
		actions(asOwner, openChannel, openType, "Choose \"Private Channel\" or \"Private\".", save),
		func() error { return g.pageShows(ctx, "") })
	if err != nil {
		return "", err
	}
	g.restore = ""
	return fmt.Sprintf("public: the admin saw the reason and D%d was revoked without a call; private again: rights confirmed", id), nil
}

// pollConflicts counts the polls that Telegram ended with 409, from the
// notifiers' logs. It is an observation: whether the frozen process still
// reads such an answer depends on timing.
func (h *harness) pollConflicts() (string, error) {
	logs, err := filepath.Glob(filepath.Join(h.env.evidence, "verify-notifier-*.log"))
	n := 0
	for _, name := range logs {
		raw, e := os.ReadFile(name)
		err = errors.Join(err, e)
		n += bytes.Count(raw, []byte("class=conflict"))
	}
	return fmt.Sprintf("%d polls ended by 409 in the notifiers' logs", n), err
}
