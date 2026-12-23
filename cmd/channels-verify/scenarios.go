package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/engine"
	"github.com/mioxin/arb-info/internal/notify"
	"github.com/mioxin/arb-info/internal/notify/telegramtest"
	"github.com/mioxin/arb-info/internal/signals"
)

// below is under the profit of the ETH route in either preset.
const below = "0.01"

type scenario struct {
	result
	check func(context.Context) (string, error)
}

func (s scenario) number() string {
	number, _, _ := strings.Cut(s.Scenario, ":")
	return number
}

// allKnown refuses a selection that names a number no scenario has.
func allKnown(only []string, checks []scenario) error {
	for _, number := range only {
		if !slices.ContainsFunc(checks, func(s scenario) bool { return s.number() == number }) {
			return fmt.Errorf("CHANNELS_ONLY: there is no scenario %q", number)
		}
	}
	return nil
}

// scenarios runs every check, also after a failure, so that the evidence
// is complete. The numbers are those of the stage 10 plan. The lost
// response is injected first and judged after its 60 s. Only scenarios that
// leave the engine and the sender running may come between: once the episode
// ends or the sender halts, nothing could repeat the send.
func (h *harness) scenarios(ctx context.Context) bool {
	var lost lostSend
	var lostErr error
	checks := []scenario{
		{result{Scenario: "7: 429",
			Inputs:   "sendMessage answers 429 with retry_after 3 twice; max_age_ms 5000; the feed runs",
			Expected: "sent at least 6 s after the first attempt, after the alert's first validity, as exactly one message"}, h.tooManyRequests},
		{result{Scenario: "10: bot rights",
			Inputs:   "a channel where the bot may not post, then a public one, then a private one with every right; then banChatMember answers \"not enough rights\" until it is cleared",
			Expected: "no channel alert and the error on the admin's page in the first two, one message in the third; the removal shows revoke_failed, then completes and getChatMember confirms it"}, h.botRights},
		{result{Scenario: "11: channel grant, identity and revocation",
			Inputs:   "join requests from the bound account, another account and for another chat; an untracked join; a second account bound to the user; a blocked bot; the grant removed",
			Expected: "only the bound account joins; the untracked one is removed and audited; the first account is out before the second may join; a blocked bot changes nothing; removed within 10 s with its link revoked"}, h.channelAccess},
		{result{Scenario: "15: integration examples",
			Inputs:   "docs/api/examples/rest.sh and wsclient with a platform key; a view change on wsclient's input; the key is revoked",
			Expected: "rest.sh prints every section; wsclient prints a snapshot, consecutive changes, a new snapshot of the other view with its changes, and 4401 within 5 s of the revocation"}, h.examples},
		{result{Scenario: "8: lost response",
			Inputs:   "sendMessage takes effect, then the connection drops; the opportunity goes on",
			Expected: "unknown in the user's log, exactly one message, no retry within 60 s, while other alerts of the same episode reach the same chat"},
			func(ctx context.Context) (string, error) {
				if lostErr != nil {
					return "", lostErr
				}
				return h.lostResponse(ctx, lost)
			}},
		{result{Scenario: "12: revocation of personal alerts",
			Inputs:   "two users with the same rule and an alert held back by retry_after 8; the bot grant of one is removed; then a new episode",
			Expected: "the pending alert becomes revoked, no call and no new alert follow the removal; the other user gets both alerts"}, h.revocation},
		{result{Scenario: "9: expired before send",
			Inputs:   "sendMessage answers 429 with retry_after 10 once; the engine stops; max_age_ms 5000",
			Expected: "expired, no further call for that alert; the next episode alerts in the same chat"}, h.expiry},
		{result{Scenario: "14: rejected token",
			Inputs:   "every method answers 401 while three alerts are due, until just after a rejected getMe probe",
			Expected: "the sender halts, the admin's channel page shows it, no alert becomes unknown; sending resumes within 60 s without a restart"}, h.rejectedToken},
		{result{Scenario: "13: notifier failover",
			Inputs:   "two notifiers with alerts due; (a) the leader's lock session is terminated, (b) the new leader is stopped with SIGSTOP during a send and resumed while alerts are due",
			Expected: "the standby leads within 3 s and 8 s and its consumer advances within 20 s; the resumed process sends nothing; at most one message per delivery and per dedup key"}, h.failover},
		{result{Scenario: "6: fee parity, deduplication and replay",
			Inputs:   "max_age_ms 60000; per preset one rule between the two profits and one below both; then the durable is recreated before the first event the rules saw",
			Expected: "the rule between fires for fee-low only, the rules below once per view, with the values of REST; the replay alerts nobody and replay_guarded grows"}, h.parityAndReplay},
		{result{Scenario: "messages match the delivery log",
			Inputs:   "every alert and sendMessage call of this run",
			Expected: "one message per sent or unknown alert, none for any other"}, h.messagesMatchLog},
		// Last: it takes the stand's notifier from the double to Telegram.
		{result{Scenario: "17: live Telegram",
			Inputs:   "QA_TELEGRAM_LIVE=1 with a test bot, a private test channel and an optional joined test account; or guided, with a person at both accounts",
			Expected: "the bot's rights and the channel's privacy are confirmed, one alert is sent, the account is removed; guided: every step of guided.go"}, h.live},
	}
	if err := allKnown(h.env.only, checks); err != nil {
		log.Printf("FAIL: %v", err)
		return false
	}
	if h.env.selected("8") {
		lost, lostErr = h.loseResponse(ctx)
	}
	passed := true
	for _, s := range checks {
		if !h.env.selected(s.number()) {
			continue
		}
		var err error
		s.Observed, err = s.check(ctx)
		passed = h.record(s.result, err) && passed
	}
	return passed
}

// --- 7

func (h *harness) tooManyRequests(ctx context.Context) (string, error) {
	const retryAfter = 3
	u, err := h.subscriber(ctx, "limited")
	if err != nil {
		return "", err
	}
	if err := h.refused(ctx, u, retryAfter, 2); err != nil {
		return "", err
	}
	id, err := h.rule(ctx, u, feeLow, below)
	if err != nil {
		return "", err
	}
	d, err := h.onlyDelivery(ctx, u, id, "sent", 2*alertWithin)
	if err != nil {
		return "", err
	}
	calls, err := h.sends(ctx, u)
	if err != nil {
		return "", err
	}
	calls = sendsOf(calls, d.ID)
	if len(calls) != 3 || messages(calls) != 1 || calls[2].MessageID == 0 || d.Attempts != 3 {
		return "", fmt.Errorf("%d calls created %d messages in %d attempts, want two refusals and one message", len(calls), messages(calls), d.Attempts)
	}
	waited := calls[2].At.Sub(calls[0].At)
	observed := fmt.Sprintf("D%d: 2 refusals, 1 message %d ms after the first attempt", d.ID, waited.Milliseconds())
	if waited < 2*retryAfter*time.Second {
		return observed, errors.New("sent before both retry_after passed")
	}
	if d.ExpiresAt <= calls[2].At.UnixMilli() {
		return observed, errors.New("sent after its validity")
	}
	return observed, nil
}

// --- 12

func (h *harness) revocation(ctx context.Context) (string, error) {
	revoked, err := h.subscriber(ctx, "revoked")
	if err != nil {
		return "", err
	}
	kept, err := h.subscriber(ctx, "kept")
	if err != nil {
		return "", err
	}
	var rules [2]string
	for i, u := range []user{revoked, kept} {
		if err := h.refused(ctx, u, 8, 1); err != nil {
			return "", err
		}
		if rules[i], err = h.rule(ctx, u, feeLow, below); err != nil {
			return "", err
		}
	}
	for i, u := range []user{revoked, kept} {
		if _, err := h.onlyDelivery(ctx, u, rules[i], "retry_wait", alertWithin); err != nil {
			return "", err
		}
	}
	if err := h.api(ctx, h.admin, "DELETE", "/v1/admin/users/"+revoked.id+"/grants/"+access.GrantBot, nil, nil, http.StatusNoContent); err != nil {
		return "", err
	}
	removed := time.Now()
	pending, err := h.onlyDelivery(ctx, revoked, rules[0], "revoked", alertWithin)
	if err != nil {
		return "", err
	}
	first, err := h.onlyDelivery(ctx, kept, rules[1], "sent", alertWithin)
	if err != nil {
		return "", err
	}
	// The contract gives the rule cache 2 s. A new episode after them would
	// alert the revoked user again with the same rule: a revoked alert does
	// not count for the rule's minimum interval. A sent one does (600 s by
	// default, longer than this run), so the other user needs a new rule.
	if err := sleepUntil(ctx, removed.Add(2*time.Second)); err != nil {
		return "", err
	}
	if err := h.restartEngine(ctx, h.env.topology); err != nil {
		return "", err
	}
	again, err := h.rule(ctx, kept, feeLow, below)
	if err != nil {
		return "", err
	}
	second, err := h.onlyDelivery(ctx, kept, again, "sent", 2*alertWithin)
	if err != nil {
		return "", err
	}
	if second.Payload.EpisodeID == first.Payload.EpisodeID {
		return "", errors.New("the restarted engine opened no new episode")
	}
	all, err := h.deliveries(ctx, revoked)
	if err != nil {
		return "", err
	}
	calls, err := h.sends(ctx, revoked)
	if err != nil {
		return "", err
	}
	late := 0
	for _, c := range calls {
		if c.At.After(removed) {
			late++
		}
	}
	observed := fmt.Sprintf("D%d revoked; %d calls to the user after the removal, %d alerts in the log; the other user got D%d and D%d",
		pending.ID, late, len(all), first.ID, second.ID)
	if late != 0 || len(all) != 1 {
		return observed, errors.New("the revoked user was alerted")
	}
	return observed, nil
}

// --- 9

// expiry stops the engine rather than a venue. Without a venue the engine
// would withdraw the signal when it expires, and the withdrawal ends the
// alert as superseded before its retry is due.
func (h *harness) expiry(ctx context.Context) (string, error) {
	u, err := h.subscriber(ctx, "expired")
	if err != nil {
		return "", err
	}
	if err := h.refused(ctx, u, 10, 1); err != nil {
		return "", err
	}
	id, err := h.rule(ctx, u, feeLow, below)
	if err != nil {
		return "", err
	}
	if _, err := h.onlyDelivery(ctx, u, id, "retry_wait", alertWithin); err != nil {
		return "", err
	}
	h.engine.Stop()
	d, expiredErr := h.onlyDelivery(ctx, u, id, "expired", 2*alertWithin)
	// The other scenarios need the engine, whatever came of this one.
	if err := errors.Join(expiredErr, h.startEngine(ctx, h.env.topology)); err != nil {
		return "", err
	}
	// The same rule alerts on the new episode, which also shows that the
	// chat could have received the expired alert.
	var next delivery
	err = waitUntil(ctx, 2*alertWithin, "the next episode alerts", func() error {
		all, err := h.deliveries(ctx, u)
		if err == nil && (len(all) != 2 || all[0].State != "sent") {
			err = fmt.Errorf("%d deliveries, the last is %s", len(all), all[0].State)
		}
		if err == nil {
			next = all[0]
		}
		return err
	})
	if err != nil {
		return "", err
	}
	calls, err := h.sends(ctx, u)
	if err != nil {
		return "", err
	}
	old := sendsOf(calls, d.ID)
	observed := fmt.Sprintf("D%d expired after %d refused call(s) and %d messages; D%d of the next episode was sent",
		d.ID, len(old), messages(old), next.ID)
	if len(old) != 1 || messages(old) != 0 || messages(sendsOf(calls, next.ID)) != 1 {
		return observed, errors.New("want one refused call and no message for the expired alert, and one message for the next")
	}
	return observed, nil
}

// --- 8

// quietFor is how long a send with an unknown outcome must not be repeated.
const quietFor = 60 * time.Second

type lostSend struct {
	user  user
	alert delivery
	call  telegramtest.Call
	// others are rules whose alerts reach the same chat meanwhile.
	others []string
}

// loseResponse drops the answer to one alert, then lets seven more alerts
// go to the same chat.
func (h *harness) loseResponse(ctx context.Context) (l lostSend, err error) {
	if l.user, err = h.subscriber(ctx, "lost"); err != nil {
		return l, err
	}
	if err := h.control(ctx, "fault", telegramtest.Fault{Method: "sendMessage", ChatID: l.user.chat, Lost: true}); err != nil {
		return l, err
	}
	id, err := h.rule(ctx, l.user, feeLow, below)
	if err != nil {
		return l, err
	}
	if l.alert, err = h.onlyDelivery(ctx, l.user, id, "unknown", alertWithin); err != nil {
		return l, err
	}
	calls, err := h.sends(ctx, l.user)
	if err != nil {
		return l, err
	}
	if calls = sendsOf(calls, l.alert.ID); len(calls) != 1 || calls[0].MessageID == 0 {
		return l, fmt.Errorf("the lost send was recorded as %d calls and %d messages", len(calls), messages(calls))
	}
	l.call = calls[0]
	for range 7 {
		other, err := h.rule(ctx, l.user, feeLow, below)
		if err != nil {
			return l, err
		}
		l.others = append(l.others, other)
	}
	return l, nil
}

func (h *harness) lostResponse(ctx context.Context, l lostSend) (string, error) {
	if err := sleepUntil(ctx, l.call.At.Add(quietFor)); err != nil {
		return "", err
	}
	// One more alert after the interval: the chat was open to its end.
	last, err := h.rule(ctx, l.user, feeLow, below)
	if err != nil {
		return "", err
	}
	for _, id := range append(l.others, last) {
		other, err := h.onlyDelivery(ctx, l.user, id, "sent", alertWithin)
		if err != nil {
			return "", err
		}
		if other.Payload.EpisodeID != l.alert.Payload.EpisodeID {
			return "", errors.New("the episode of the lost alert ended, so nothing could have repeated it")
		}
	}
	d, err := h.onlyDelivery(ctx, l.user, l.alert.RuleID, "unknown", alertWithin)
	if err != nil {
		return "", err
	}
	calls, err := h.sends(ctx, l.user)
	if err != nil {
		return "", err
	}
	quiet := time.Since(l.call.At).Round(time.Millisecond)
	same := sendsOf(calls, d.ID)
	observed := fmt.Sprintf("D%d unknown after %d attempt(s); %d call(s) and %d message(s) in %s; %d other alerts of the episode reached the chat",
		d.ID, d.Attempts, len(same), messages(same), quiet, len(l.others)+1)
	if d.Attempts != 1 || len(same) != 1 || messages(same) != 1 {
		return observed, errors.New("the lost send was repeated")
	}
	return observed, nil
}

// --- 14

func (h *harness) rejectedToken(ctx context.Context) (string, error) {
	const (
		alerts      = 3
		probeEvery  = 60 * time.Second // checkRightsEvery of the notifier
		resumeBound = 60 * time.Second
	)
	u, err := h.subscriber(ctx, "halted")
	if err != nil {
		return "", err
	}
	before, err := h.stateCounts(ctx)
	if err != nil {
		return "", err
	}
	started, err := status(ctx, h.notifier)
	if err != nil {
		return "", err
	}
	probe := func() (time.Time, error) {
		calls, err := h.calls(ctx)
		if err != nil {
			return time.Time{}, err
		}
		for _, c := range slices.Backward(calls) {
			if c.Method == "getMe" {
				return c.At, nil
			}
		}
		return time.Time{}, errors.New("no getMe call")
	}
	// The send itself must meet the 401, not a probe just before it.
	err = waitUntil(ctx, probeEvery, "no probe is imminent", func() error {
		last, err := probe()
		if err == nil && time.Since(last) > probeEvery-15*time.Second {
			err = errors.New("the next probe is due")
		}
		return err
	})
	if err != nil {
		return "", err
	}
	if err := h.control(ctx, "fault", telegramtest.Fault{Status: http.StatusUnauthorized, Description: "Unauthorized", Times: -1}); err != nil {
		return "", err
	}
	acceptToken := func() error { return h.control(ctx, "clear", nil) }
	defer func() { // the next scenario needs the sender, also after a failure
		_ = acceptToken()
		_, _ = h.senderState(ctx, "running", resumeBound)
	}()
	for range alerts {
		if _, err := h.rule(ctx, u, feeLow, below); err != nil {
			return "", err
		}
	}
	reason, err := h.senderState(ctx, "halted", alertWithin)
	if err != nil {
		return "", err
	}
	if reason == "" {
		return "", errors.New("the halt shows no reason to the admin")
	}
	// The first alert halts the sender; the others may be armed later.
	err = waitUntil(ctx, alertWithin, "every alert is due", func() error {
		all, err := h.deliveries(ctx, u)
		if err == nil && len(all) != alerts {
			err = fmt.Errorf("%d alerts", len(all))
		}
		return err
	})
	if err != nil {
		return "", err
	}
	halted := time.Now()
	// The token works again just after a probe was rejected: the longest
	// possible wait for the next one.
	err = waitUntil(ctx, probeEvery+5*time.Second, "a probe is rejected", func() error {
		last, err := probe()
		if err == nil && !last.After(halted) {
			err = errors.New("no probe since the halt")
		}
		return err
	})
	if err != nil {
		return "", err
	}
	due, err := h.deliveries(ctx, u)
	if err != nil {
		return "", err
	}
	calls, err := h.sends(ctx, u)
	if err != nil {
		return "", err
	}
	// The first send is the confirmation of the link.
	if len(calls) != 2 || messages(calls) != 1 || len(due) != alerts ||
		slices.ContainsFunc(due, func(d delivery) bool { return d.State != "pending" || d.Attempts != 0 }) {
		return "", fmt.Errorf("while halted: %d calls, %d alerts %+v; want one rejected call and every alert pending", len(calls)-1, len(due), due)
	}
	restored := time.Now()
	if err := acceptToken(); err != nil {
		return "", err
	}
	err = waitUntil(ctx, resumeBound+alertWithin, "every alert is sent", func() error {
		all, err := h.deliveries(ctx, u)
		if err == nil && (len(all) != alerts || slices.ContainsFunc(all, func(d delivery) bool { return d.State != "sent" })) {
			err = errors.New("alerts are still due")
		}
		return err
	})
	if err != nil {
		return "", err
	}
	if calls, err = h.sends(ctx, u); err != nil {
		return "", err
	}
	after, err := h.stateCounts(ctx)
	if err != nil {
		return "", err
	}
	now, err := status(ctx, h.notifier)
	if err != nil {
		return "", err
	}
	resumed := calls[2].At.Sub(restored)
	observed := fmt.Sprintf("halted (%s) for %s with 1 call and %d alerts pending; resumed after %d ms; %d new unknown; leader terms %d then %d",
		reason, restored.Sub(halted).Round(time.Second), alerts, resumed.Milliseconds(),
		after["unknown"]-before["unknown"], started.Terms, now.Terms)
	switch {
	case resumed > resumeBound:
		return observed, fmt.Errorf("resumed later than %s", resumeBound)
	case after["unknown"] != before["unknown"]:
		return observed, errors.New("the halt left unknown alerts")
	case now.Terms != started.Terms:
		return observed, errors.New("the leader's term restarted")
	}
	return observed, nil
}

// senderState waits until the admin's channel page shows the state, and
// returns the reason shown with it.
func (h *harness) senderState(ctx context.Context, want string, within time.Duration) (string, error) {
	var page channelPage
	err := waitUntil(ctx, within, "the admin sees the sender "+want, func() (err error) {
		if page, err = h.channelPage(ctx); err == nil && page.SenderState != want {
			err = fmt.Errorf("sender state %s", page.SenderState)
		}
		return err
	})
	return page.SenderError, err
}

// --- 6

func (h *harness) parityAndReplay(ctx context.Context) (string, error) {
	if err := h.restartEngine(ctx, h.env.replayTopology); err != nil {
		return "", err
	}
	u, err := h.subscriber(ctx, "parity", access.GrantAPI)
	if err != nil {
		return "", err
	}
	var low, high engine.Signal
	err = waitUntil(ctx, 2*alertWithin, "both views have the ETH signal", func() (err error) {
		if low, err = h.signal(ctx, u, feeLow); err == nil {
			high, err = h.signal(ctx, u, feeHigh)
		}
		if err == nil && (low.MaxAgeMS != 60_000 || high.MaxAgeMS != 60_000) {
			err = errors.New("a signal of the previous engine")
		}
		return err
	})
	if err != nil {
		return "", err
	}
	between, err := middle(low.NetProfitQuote, high.NetProfitQuote)
	if err != nil {
		return "", err
	}
	watching, stopWatching := context.WithCancel(ctx)
	defer stopWatching()
	lowView, err := h.watch(watching, u, feeLow)
	if err != nil {
		return "", err
	}
	highView, err := h.watch(watching, u, feeHigh)
	if err != nil {
		return "", err
	}
	// Every event the rules see comes after this position.
	stream, err := h.js.Stream(ctx, signals.StreamName)
	if err != nil {
		return "", err
	}
	info, err := stream.Info(ctx)
	if err != nil {
		return "", err
	}
	start := info.State.LastSeq

	views := []struct{ preset, threshold string }{{feeLow, between}, {feeLow, below}, {feeHigh, below}, {feeHigh, between}}
	rules := make([]string, len(views))
	for i, v := range views {
		if rules[i], err = h.rule(ctx, u, v.preset, v.threshold); err != nil {
			return "", err
		}
	}
	quiet := rules[3] // fee-high never reaches the threshold
	var alerts []delivery
	for _, id := range rules[:3] {
		d, err := h.onlyDelivery(ctx, u, id, "sent", alertWithin)
		if err != nil {
			return "", err
		}
		alerts = append(alerts, d)
	}
	calls, err := h.sends(ctx, u)
	if err != nil {
		return "", err
	}
	for i, v := range []*view{lowView, lowView, highView} {
		d := alerts[i]
		s, err := v.await(ctx, d.Payload.EpisodeID, d.Payload.Revision)
		if err != nil {
			return "", err
		}
		if of := sendsOf(calls, d.ID); len(of) != 1 || of[0].Text != alertText(h.env.webURL, s, d.ID) {
			return "", fmt.Errorf("D%d: %d messages, or a text that differs from revision %d of %s", d.ID, len(of), s.Revision, s.EpisodeID)
		}
	}
	// The opportunity goes on for ten more revisions in both views.
	if low, err = h.equalsREST(ctx, u, lowView, alerts[0].Payload.Revision+10); err != nil {
		return "", err
	}
	if high, err = h.equalsREST(ctx, u, highView, alerts[2].Payload.Revision+10); err != nil {
		return "", err
	}
	if low.EpisodeID != alerts[0].Payload.EpisodeID || high.EpisodeID != alerts[2].Payload.EpisodeID {
		return "", errors.New("the opportunity was interrupted")
	}
	unchanged := func() error {
		all, err := h.deliveries(ctx, u)
		if err != nil {
			return err
		}
		if n := len(ofRule(all, quiet)); n != 0 {
			return fmt.Errorf("the rule above the fee-high profit alerted %d times", n)
		}
		for _, id := range rules[:3] {
			if n := len(ofRule(all, id)); n != 1 {
				return fmt.Errorf("a rule alerted %d times", n)
			}
		}
		return nil
	}
	if err := unchanged(); err != nil {
		return "", err
	}
	observed := fmt.Sprintf("threshold %s between %s (fee-low) and %s (fee-high): 3 alerts equal to REST, none from fee-high",
		between, low.NetProfitQuote, high.NetProfitQuote)

	replay, err := h.replay(ctx, start)
	observed += "; " + replay
	if err != nil {
		return observed, err
	}
	// A new rule still alerts, so the silence was not a stopped sender.
	control, err := h.rule(ctx, u, feeLow, below)
	if err != nil {
		return observed, err
	}
	if _, err := h.onlyDelivery(ctx, u, control, "sent", alertWithin); err != nil {
		return observed, err
	}
	if calls, err = h.sends(ctx, u); err != nil {
		return observed, err
	}
	if len(calls) != 5 {
		return observed, fmt.Errorf("%d messages in the chat, want the confirmation, 3 alerts and the control", len(calls))
	}
	return observed + "; a new rule then alerted", unchanged()
}

// middle is the mean of two decimals.
func middle(a, b string) (string, error) {
	x, ok1 := new(big.Rat).SetString(a)
	y, ok2 := new(big.Rat).SetString(b)
	if !ok1 || !ok2 || x.Cmp(y) <= 0 {
		return "", fmt.Errorf("the fee-low profit %q is not above the fee-high profit %q", a, b)
	}
	return x.Add(x, y).Quo(x, big.NewRat(2, 1)).FloatString(4), nil
}

// alertText is the message the decision document describes, written from
// the API's signal alone.
func alertText(web string, s engine.Signal, id int64) string {
	clock := func(ms int64) string { return time.UnixMilli(ms).UTC().Format("15:04:05") + " UTC" }
	return strings.Join([]string{
		s.Buy.BaseAssetID + ": buy " + s.Buy.Venue + " → sell " + s.Sell.Venue,
		"View " + s.PresetVersion + ", " + s.RequestedQuote + " " + s.Buy.QuoteAssetID,
		"Net profit " + s.NetProfitQuote + " " + s.Buy.QuoteAssetID + ", return " + s.ReturnOnPurchaseCostPct + "%",
		"Data " + clock(min(s.Buy.SourceTimeMS, s.Sell.SourceTimeMS)) + ", calculated " + clock(s.CalculatedAtMS) +
			", valid until " + clock(s.ExpiresAtMS),
		web + "/#/signals/" + s.EpisodeID,
	}, "\n") + reference(id)
}

// replay stops the notifier, recreates its durable at the stream position
// from, moves the stored offset with it, and starts the notifier again. It
// returns once the consumer has passed the stream's position at the stop.
func (h *harness) replay(ctx context.Context, from uint64) (string, error) {
	h.notifier.Stop()
	stream, err := h.js.Stream(ctx, signals.StreamName)
	if err != nil {
		return "", err
	}
	info, err := stream.Info(ctx)
	if err != nil {
		return "", err
	}
	if err := h.js.DeleteConsumer(ctx, signals.StreamName, notify.ConsumerName); err != nil {
		return "", err
	}
	cfg := signals.ConsumerConfig(notify.ConsumerName, notify.DefaultAckWait)
	cfg.DeliverPolicy, cfg.OptStartSeq = jetstream.DeliverByStartSequencePolicy, from
	if _, err := h.js.CreateConsumer(ctx, signals.StreamName, cfg); err != nil {
		return "", err
	}
	// The offset is the last handled message, so the replay is no gap.
	tag, err := h.db.Exec(ctx, `UPDATE arb.notify_consumer_offset SET stream_seq = $1 WHERE consumer = $2`, int64(from)-1, notify.ConsumerName)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() != 1 {
		return "", errors.New("the notifier has no stored offset")
	}
	if h.notifier, err = h.startNotifier(ctx, h.env.telegramURL); err != nil {
		return "", err
	}
	var s notifierStatus
	err = waitUntil(ctx, 2*alertWithin, "the replay is consumed", func() (err error) {
		if s, err = status(ctx, h.notifier); err == nil && (s.ConsumerSeq == nil || uint64(*s.ConsumerSeq) <= info.State.LastSeq) {
			err = errors.New("the consumer is behind")
		}
		return err
	})
	if err != nil {
		return "", err
	}
	// /status reads its counters before the position, so only a second
	// answer surely counts every replayed event.
	if s, err = status(ctx, h.notifier); err != nil {
		return "", err
	}
	observed := fmt.Sprintf("replay of %d events: replay_guarded %d, deliveries_inserted %d, expired_skipped %d, refresh_requests %d",
		info.State.LastSeq-from+1, s.ReplayGuarded, s.Inserted, s.ExpiredSkipped, s.Refreshes)
	switch {
	case s.ReplayGuarded == 0:
		return observed, errors.New("no replayed event reached the guard")
	case s.ExpiredSkipped != 0:
		return observed, errors.New("replayed events had expired")
	case s.Refreshes != 0:
		return observed, errors.New("the replay was taken for a gap")
	case s.Inserted != 0:
		return observed, errors.New("the replay inserted alerts")
	}
	return observed, nil
}

// --- the whole run

func (h *harness) messagesMatchLog(ctx context.Context) (string, error) {
	calls, err := h.calls(ctx)
	if err != nil {
		return "", err
	}
	rows, err := h.db.Query(ctx, `SELECT delivery_id, state FROM arb.notify_deliveries WHERE delivery_id > $1`, h.firstDelivery)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	alerts, total := 0, 0
	for rows.Next() {
		var id int64
		var state string
		if err := rows.Scan(&id, &state); err != nil {
			return "", err
		}
		want := 0
		if state == "sent" || state == "unknown" {
			want = 1
		}
		if got := messages(sendsOf(calls, id)); got != want {
			return "", fmt.Errorf("D%d is %s and has %d messages", id, state, got)
		}
		alerts++
		total += want
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if total == 0 {
		return "", errors.New("no alert was sent")
	}
	return fmt.Sprintf("%d alerts, %d messages", alerts, total), nil
}
