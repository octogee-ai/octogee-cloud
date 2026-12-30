package chatproxy

import (
	"context"
	"regexp"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/turncap"
)

var nativeRunID = regexp.MustCompile("^[!-~]{1,256}$")

// Native Mattermost ingress carries the actual input post, including for
// replies to another user's thread. Never infer the actor from the root.
func (p *ChatProxy) nativeTurn(ctx context.Context, b *HTTPRuntimeBroker, in fields) error {
	const keys = "schemaVersion phase agentId runId sessionKey mainChannelId mainRootPostId inputPostId senderId"
	if !only(in, keys) || num(in, "schemaVersion") != 1 || !oneOf(in["phase"], "started touch finished") ||
		!nativeRunID.MatchString(field(in, "runId")) || !nativeID.MatchString(field(in, "inputPostId")) || !nativeID.MatchString(field(in, "senderId")) {
		return invalid("invalid_native_turn")
	}
	reg := p.cfg.TurnRegistry
	if !reg.HasSigner() {
		return unavailable
	}
	rec := turncap.TurnRecord{
		AgentID: field(in, "agentId"), RunID: field(in, "runId"), ChannelID: field(in, "mainChannelId"), TurnID: field(in, "mainRootPostId"),
		NativeSessionKey: field(in, "sessionKey"), NativeInputPostID: field(in, "inputPostId"), ActorMattermostUserID: field(in, "senderId"),
	}
	ref := fields{"origin": "human", "agentId": rec.AgentID, "sessionKey": rec.NativeSessionKey, "conversationId": rec.ChannelID,
		"mainChannelId": rec.ChannelID, "turnId": rec.TurnID, "mainRootPostId": rec.TurnID, "runId": rec.RunID, "inputPostId": rec.NativeInputPostID}
	_, peer, err := activityRoute(ref)
	if err != nil || peer != "" && peer != rec.ActorMattermostUserID {
		return denied
	}
	if in["phase"] == "touch" {
		if !reg.TouchNativeRun(rec) {
			return denied
		}
		return nil
	}
	finish := in["phase"] == "finished"
	if finish {
		done, err := reg.FinishNativeRun(rec, false)
		if err != nil {
			return denied
		}
		if done {
			return nil
		}
	}
	// Use a fresh binding. The native route never publishes an activity post
	// or populates the activity writer's cache before verifying the sender.
	w := activityWriter{ctx: ctx, broker: b, ref: ref, base: p.cfg.MMInternalURL}
	if err := w.bind(&activityCache{}); err != nil {
		return err
	}
	if err := w.verifyMain(); err != nil {
		return err
	}
	if w.senderMM != rec.ActorMattermostUserID {
		return denied
	}
	// Resolve the actor before claiming the receipt. An unavailable lookup
	// must remain retryable and cannot establish an external identity.
	var human turncap.TurnRecord
	if !finish {
		human, err = w.humanTurn(w.senderMM)
		if err != nil {
			return unavailable
		}
		human.NativeSessionKey, human.NativeInputPostID = rec.NativeSessionKey, rec.NativeInputPostID
	}
	// One committed receipt consumes this run even across an Edge restart.
	// A finish arriving first consumes the same key and cannot open a turn.
	w.key = digest(canonical([]string{"native-turn-v1", rec.ChannelID, rec.RunID}))
	claim, err := w.claimAt(digest(canonical(ref)), w.main)
	if err != nil {
		return err
	}
	// Receipt + identity are necessary but insufficient for recovery. The
	// process that claimed the lease must still hold its unconsumed proof.
	proof := digest(canonical([]any{w.key, w.lease, ref, w.senderMM}))
	if claim["outcome"] != "duplicate" {
		if !finish && !reg.BeginNativeStart(rec, proof) {
			return conflict
		}
		if err := w.update("commit", nil); err != nil {
			return err
		}
	}
	if finish {
		if _, err := reg.FinishNativeRun(rec, true); err != nil {
			return denied
		}
		return nil
	}
	if w.hasFinalizedReceipt(p) {
		return conflict
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !reg.ConsumeNativeStart(rec, proof) {
		if claim["outcome"] == "duplicate" && reg.HasActiveNativeRun(human) {
			return nil
		}
		return conflict
	}
	if err := reg.RecordTurn(human); err != nil {
		return conflict
	}
	return nil
}
