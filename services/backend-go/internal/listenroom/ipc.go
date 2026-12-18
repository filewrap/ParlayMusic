package listenroom

// listenroom.* UDS actions (contracts/ipc.json, DESIGN-UNIFY §6):
// the core's companion room commands/callbacks/inline confirmation
// and group-room lifecycle talk to the room authority here. The
// core passes member/authority facts it verified live via TDLib
// in the payload; RecordMembership (listenroom.membership) caches
// them for the Mini App gateway.

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"parlay/backend-go/internal/uds"
)

func ipcErr(err error) error {
	if re, ok := err.(*Error); ok {
		code := uds.ErrBadRequest
		switch re.Status {
		case 403, 401:
			code = uds.ErrUnauthorized
		case 404, 410:
			code = uds.ErrNotFound
		case 501, 503, 504:
			code = uds.ErrEngineUnavailable
		}
		// Preserve the room error code for the core's card.
		return uds.NewHandlerError(code, re.Code+": "+re.Message)
	}
	return err
}

func decode(req uds.Request, dst any) error {
	if len(req.Payload) == 0 {
		return nil
	}
	if err := json.Unmarshal(req.Payload, dst); err != nil {
		return uds.NewHandlerError(uds.ErrBadRequest, fmt.Sprintf("bad listenroom request: %v", err))
	}
	return nil
}

type verifiedPayload struct {
	Member    *bool `json:"member"`
	Authority *bool `json:"authority"`
}

func (vp verifiedPayload) verified() *Verified {
	if vp.Member == nil && vp.Authority == nil {
		return nil
	}
	return &Verified{Member: vp.Member, Authority: vp.Authority}
}

// Register wires listenroom.* onto the UDS server.
func Register(srv *uds.Server, svc *Service) {
	srv.Register("listenroom.create", func(ctx context.Context, req uds.Request) (any, error) {
		var p struct {
			OwnerID   int64  `json:"owner_id"`
			InvitedID *int64 `json:"invited_id"`
			Duration  int    `json:"duration"`
		}
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		if p.OwnerID == 0 && req.HasUserID {
			p.OwnerID = req.UserID
		}
		if p.Duration == 0 {
			p.Duration = 7200
		}
		snap, err := svc.CreatePersonal(ctx, p.OwnerID, p.InvitedID, p.Duration)
		if err != nil {
			return nil, ipcErr(err)
		}
		return map[string]any{"room": snap, "room_url": svc.RoomURL(snap.ID)}, nil
	})
	srv.Register("listenroom.ensure_group", func(ctx context.Context, req uds.Request) (any, error) {
		var p struct {
			verifiedPayload
			ChatID  int64 `json:"chat_id"`
			CallID  int64 `json:"call_id"`
			OwnerID int64 `json:"owner_id"`
		}
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		if p.ChatID == 0 && req.HasChatID {
			p.ChatID = req.ChatID
		}
		if p.OwnerID == 0 && req.HasUserID {
			p.OwnerID = req.UserID
		}
		snap, err := svc.EnsureGroup(ctx, p.ChatID, p.CallID, p.OwnerID, p.verified())
		if err != nil {
			return nil, ipcErr(err)
		}
		return map[string]any{"room": snap, "room_url": svc.RoomURL(snap.ID)}, nil
	})
	srv.Register("listenroom.end_group", func(ctx context.Context, req uds.Request) (any, error) {
		var p struct {
			ChatID int64  `json:"chat_id"`
			Reason string `json:"reason"`
		}
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		if p.ChatID == 0 && req.HasChatID {
			p.ChatID = req.ChatID
		}
		if err := svc.EndGroup(p.ChatID, p.Reason); err != nil {
			return nil, ipcErr(err)
		}
		return map[string]any{"ok": true}, nil
	})
	srv.Register("listenroom.set_recovering", func(ctx context.Context, req uds.Request) (any, error) {
		var p struct {
			ChatID int64  `json:"chat_id"`
			Reason string `json:"reason"`
		}
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		if p.ChatID == 0 && req.HasChatID {
			p.ChatID = req.ChatID
		}
		if err := svc.SetRecovering(ctx, p.ChatID, p.Reason); err != nil {
			return nil, ipcErr(err)
		}
		return map[string]any{"ok": true}, nil
	})
	srv.Register("listenroom.publish_playback", func(ctx context.Context, req uds.Request) (any, error) {
		var p struct {
			ChatID   int64    `json:"chat_id"`
			Playback Playback `json:"playback"`
		}
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		if p.ChatID == 0 && req.HasChatID {
			p.ChatID = req.ChatID
		}
		if err := svc.PublishPlayback(ctx, p.ChatID, p.Playback); err != nil {
			return nil, ipcErr(err)
		}
		return map[string]any{"ok": true}, nil
	})
	srv.Register("listenroom.join", func(ctx context.Context, req uds.Request) (any, error) {
		var p struct {
			verifiedPayload
			RoomID   string `json:"room_id"`
			User     User   `json:"user"`
			Password string `json:"password"`
		}
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		snap, err := svc.Join(ctx, p.RoomID, p.User, p.Password, p.verified())
		if err != nil {
			return nil, ipcErr(err)
		}
		return map[string]any{"room": snap, "room_url": svc.RoomURL(snap.ID)}, nil
	})
	srv.Register("listenroom.state", func(ctx context.Context, req uds.Request) (any, error) {
		var p struct {
			verifiedPayload
			RoomID string `json:"room_id"`
			UserID int64  `json:"user_id"`
		}
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		if p.UserID == 0 && req.HasUserID {
			p.UserID = req.UserID
		}
		snap, err := svc.Snapshot(ctx, p.RoomID, p.UserID, p.verified())
		if err != nil {
			return nil, ipcErr(err)
		}
		return map[string]any{"room": snap, "room_url": svc.RoomURL(snap.ID)}, nil
	})
	srv.Register("listenroom.action", func(ctx context.Context, req uds.Request) (any, error) {
		var p struct {
			verifiedPayload
			RoomID           string          `json:"room_id"`
			UserID           int64           `json:"user_id"`
			ActionID         string          `json:"action_id"`
			ExpectedRevision int64           `json:"expected_revision"`
			Action           string          `json:"action"`
			Payload          json.RawMessage `json:"payload"`
		}
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		if p.UserID == 0 && req.HasUserID {
			p.UserID = req.UserID
		}
		result, err := svc.Action(ctx, p.RoomID, p.UserID, p.ActionID, p.ExpectedRevision, p.Action, p.Payload, p.verified())
		if err != nil {
			return nil, ipcErr(err)
		}
		if result.Pending {
			return map[string]any{"status": "pending"}, nil
		}
		return map[string]any{"room": result.Snapshot, "room_url": svc.RoomURL(result.Snapshot.ID)}, nil
	})
	srv.Register("listenroom.list", func(ctx context.Context, req uds.Request) (any, error) {
		var p struct {
			UserID int64 `json:"user_id"`
		}
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		if p.UserID == 0 && req.HasUserID {
			p.UserID = req.UserID
		}
		rooms, err := svc.ListForUser(ctx, p.UserID)
		if err != nil {
			return nil, ipcErr(err)
		}
		return map[string]any{"rooms": rooms}, nil
	})
	srv.Register("listenroom.membership", func(ctx context.Context, req uds.Request) (any, error) {
		var p struct {
			UserID    int64 `json:"user_id"`
			ChatID    int64 `json:"chat_id"`
			Member    bool  `json:"member"`
			Authority bool  `json:"authority"`
			TTLSec    int   `json:"ttl_sec"`
		}
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		if p.ChatID == 0 && req.HasChatID {
			p.ChatID = req.ChatID
		}
		ttl := p.TTLSec
		if ttl <= 0 {
			ttl = 600
		}
		if err := svc.RecordMembership(p.UserID, p.ChatID, p.Member, p.Authority, time.Duration(ttl)*time.Second); err != nil {
			return nil, ipcErr(err)
		}
		return map[string]any{"ok": true}, nil
	})
	srv.Register("listenroom.callback_create", func(ctx context.Context, req uds.Request) (any, error) {
		var p struct {
			OwnerID int64           `json:"owner_id"`
			Kind    string          `json:"kind"`
			Payload json.RawMessage `json:"payload"`
		}
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		token, err := svc.CreateCallback(p.OwnerID, p.Kind, p.Payload)
		if err != nil {
			return nil, ipcErr(err)
		}
		return map[string]any{"token": token, "callback_data": "p:" + token}, nil
	})
	srv.Register("listenroom.callback_get", func(ctx context.Context, req uds.Request) (any, error) {
		var p struct {
			Token  string `json:"token"`
			UserID int64  `json:"user_id"`
		}
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		rec, ok := svc.GetCallback(p.Token)
		if !ok {
			return nil, uds.NewHandlerError(uds.ErrNotFound, "callback_expired: This action expired.")
		}
		if p.UserID != 0 && p.UserID != rec.OwnerID {
			return nil, uds.NewHandlerError(uds.ErrUnauthorized, "callback_foreign: This action belongs to another user.")
		}
		return map[string]any{"callback": rec}, nil
	})
	srv.Register("listenroom.callback_result", func(ctx context.Context, req uds.Request) (any, error) {
		var p struct {
			Token  string          `json:"token"`
			Result json.RawMessage `json:"result"`
		}
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		result, err := svc.SaveCallbackResult(p.Token, p.Result)
		if err != nil {
			return nil, uds.NewHandlerError(uds.ErrNotFound, "callback_expired: This action expired.")
		}
		return map[string]any{"result": json.RawMessage(result)}, nil
	})
	srv.Register("listenroom.dm_consent", func(ctx context.Context, req uds.Request) (any, error) {
		var p struct {
			UserID   int64 `json:"user_id"`
			Eligible *bool `json:"eligible"`
		}
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		if p.UserID == 0 && req.HasUserID {
			p.UserID = req.UserID
		}
		if p.Eligible != nil {
			if err := svc.SetDMConsent(p.UserID, *p.Eligible); err != nil {
				return nil, ipcErr(err)
			}
		}
		return map[string]any{"eligible": svc.DMConsent(p.UserID)}, nil
	})
}
