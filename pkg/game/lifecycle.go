package game

import (
	"errors"
	"time"

	"github.com/geobattles/geobattles-backend/pkg/models"
	"github.com/geobattles/geobattles-backend/pkg/websocket"
	ws "github.com/gorilla/websocket"
)

const (
	reconnectGrace   = 30 * time.Second
	returnWindow     = 90 * time.Second
	admissionWait    = 10 * time.Second
	staleAppActivity = 20 * time.Second
)

// Admission is an exact single-use upgrade reservation. Identity/capacity are
// reserved BEFORE Upgrade; no lobby lock spans the HTTP/WebSocket handshake.
type Admission struct {
	lobby      *Lobby
	id         string
	name       string
	clientID   string
	generation uint64
	previous   *playerLease
	spectating bool
	deadline   time.Time
	timer      *time.Timer // owned by lobby.mu
}

// AdmissionStatus is advisory and carries no game or other player data.
type AdmissionStatus struct {
	Code         string `json:"code"`
	Retained     bool   `json:"retained,omitempty"`
	Spectating   bool   `json:"spectating,omitempty"`
	Takeover     bool   `json:"takeover,omitempty"`
	RetryAfterMs int64  `json:"retryAfterMs,omitempty"`
}

func normalizeClientID(raw string) string {
	if len(raw) < 8 || len(raw) > 64 {
		return ""
	}
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '-' {
			continue
		}
		return ""
	}
	return raw
}

func CheckAdmission(lobbyID, id string, allowSpectating bool, cid string) AdmissionStatus {
	cid = normalizeClientID(cid)
	l := lookupLobby(lobbyID)
	if l == nil {
		return AdmissionStatus{Code: "LOBBY_NOT_FOUND"}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.admissionStatusForClientLocked(id, time.Now(), allowSpectating, cid)
}

func (l *Lobby) idleExpiredLocked(now time.Time) bool {
	return !l.idleDeadline.IsZero() && !now.Before(l.idleDeadline)
}

func (l *Lobby) seatExpiredLocked(id string, lease *playerLease, now time.Time) bool {
	return (l.isSpectatorLocked(id) || !l.matchInProgressLocked()) && !lease.expires.IsZero() && !now.Before(lease.expires)
}

func (l *Lobby) occupiedSeatsLocked() int {
	occupied := len(l.players)
	for _, reservation := range l.reservations {
		if !reservation.spectating && reservation.previous == nil {
			occupied++
		}
	}
	return occupied
}

func (l *Lobby) newPlayerStatusLocked(occupied int) string {
	if l.phase != PhaseWaiting && l.phase != PhaseFinished {
		return "GAME_IN_PROGRESS"
	}
	if occupied >= l.conf.MaxPlayers {
		return "LOBBY_FULL"
	}
	return "OK"
}

func canAutoReplace(live *websocket.Client, cid string, now time.Time) bool {
	if live == nil {
		return false
	}
	if cid != "" && live.ClientID() == cid {
		return true
	}
	return live.AppIdleAt(now) >= staleAppActivity
}

func (l *Lobby) retainedStatusLocked(id string, allowSpectating bool) AdmissionStatus {
	if l.isSpectatorLocked(id) {
		if !allowSpectating {
			return AdmissionStatus{Code: "GAME_IN_PROGRESS"}
		}
		return AdmissionStatus{Code: "OK", Retained: true, Spectating: true}
	}
	if l.starting {
		return AdmissionStatus{Code: "ROUND_STARTING", Retained: true}
	}
	return AdmissionStatus{Code: "OK", Retained: true}
}

func (l *Lobby) admissionStatusLocked(id string, now time.Time, allowSpectating bool) AdmissionStatus {
	return l.admissionStatusForClientLocked(id, now, allowSpectating, "")
}

func (l *Lobby) admissionStatusForClientLocked(id string, now time.Time, allowSpectating bool, cid string) AdmissionStatus {
	if l.closed || l.idleExpiredLocked(now) {
		return AdmissionStatus{Code: "LOBBY_NOT_FOUND"}
	}
	previous := l.leases[id]
	retained := previous != nil && !l.seatExpiredLocked(id, previous, now)
	if pending := l.reservations[id]; pending != nil {
		return AdmissionStatus{Code: "ADMISSION_PENDING", Retained: retained, RetryAfterMs: max(0, pending.deadline.Sub(now).Milliseconds())}
	}
	if retained && (l.liveLeaseLocked(id) || (l.players[id] != nil && l.players[id].Connected)) {
		if live := l.liveClientLocked(id); live != nil {
			if canAutoReplace(live, cid, now) {
				return l.retainedStatusLocked(id, allowSpectating)
			}
			return AdmissionStatus{Code: "ALREADY_CONNECTED", Retained: true, Takeover: true}
		}
		return AdmissionStatus{Code: "ALREADY_CONNECTED", Retained: true}
	}
	if previous != nil && !retained {
		return AdmissionStatus{Code: "REJOIN_EXPIRED"}
	}
	if retained {
		return l.retainedStatusLocked(id, allowSpectating)
	}
	if allowSpectating && l.canOfferSpectatingLocked() {
		if l.occupiedSpectatorsLocked() >= maxSpectators {
			return AdmissionStatus{Code: "SPECTATORS_FULL"}
		}
		return AdmissionStatus{Code: "OK", Spectating: true}
	}
	if l.starting {
		return AdmissionStatus{Code: "ROUND_STARTING"}
	}
	return AdmissionStatus{Code: l.newPlayerStatusLocked(l.occupiedSeatsLocked())}
}

func ReserveAdmission(lobbyID, id, name string, allowSpectating bool, cid string, takeover bool) (*Admission, error) {
	cid = normalizeClientID(cid)
	l := lookupLobby(lobbyID)
	if l == nil {
		return nil, errors.New("LOBBY_NOT_FOUND")
	}
	var e lobbyEffects
	l.mu.Lock()
	now := time.Now()
	status := l.admissionStatusForClientLocked(id, now, allowSpectating, cid)
	if status.Code == "ALREADY_CONNECTED" && takeover && status.Takeover {
		status = l.retainedStatusLocked(id, allowSpectating)
	}
	if status.Code != "OK" {
		l.mu.Unlock()
		if status.Code == "ADMISSION_PENDING" {
			return nil, errors.New("ALREADY_CONNECTED") // preserve the upgrade contract
		}
		return nil, errors.New(status.Code)
	}
	if old := l.liveClientLocked(id); old != nil {
		if l.isSpectatorLocked(id) {
			l.leaveSpectatorLocked(&e, old, false)
		} else {
			l.retainSeatLocked(&e, old, false)
		}
		old.MarkReplaced()
		e.closeWith(old, websocket.CloseSessionReplaced, "SESSION_REPLACED")
		if l.closed {
			l.mu.Unlock()
			l.applyEffects(e)
			return nil, errors.New("LOBBY_NOT_FOUND")
		}
	}
	l.nextLease++
	a := &Admission{lobby: l, id: id, name: name, clientID: cid, generation: l.nextLease, previous: l.leases[id], spectating: status.Spectating, deadline: now.Add(admissionWait)}
	l.reservations[id] = a
	a.timer = time.AfterFunc(time.Until(a.deadline), a.Cancel)
	l.mu.Unlock()
	l.applyEffects(e)
	return a, nil
}

func (a *Admission) Cancel() {
	l := a.lobby
	var e lobbyEffects
	l.mu.Lock()
	if l.reservations[a.id] == a {
		delete(l.reservations, a.id)
		a.timer.Stop()
		if len(l.players) == 0 && len(l.spectators) == 0 && len(l.reservations) == 0 && l.emptyTimer == nil {
			l.closeLocked(&e)
		}
	}
	l.mu.Unlock()
	l.applyEffects(e)
}

// Join finishes the reservation, publishes membership before starting the reader,
// and rolls back/close the upgraded socket if the exact reservation expired.
func (a *Admission) Join(conn *ws.Conn) {
	l := a.lobby
	c := websocket.NewClient(a.id, a.name, l.hub, conn, l, PlayerMessageHandler, l.clientLost)
	c.SetClientID(a.clientID)
	var e lobbyEffects
	l.mu.Lock()
	now := time.Now()
	if l.closed || l.idleExpiredLocked(now) || (l.starting && !a.spectating) || l.reservations[a.id] != a || l.leases[a.id] != a.previous ||
		!now.Before(a.deadline) || (a.previous != nil && l.seatExpiredLocked(a.id, a.previous, now)) {
		l.mu.Unlock()
		a.Cancel()
		c.CloseWithCode(ws.CloseTryAgainLater, "Admission expired; reconnect")
		return
	}
	if a.spectating {
		l.joinSpectatorLocked(&e, a, c)
		l.mu.Unlock()
		l.applyEffects(e)
		go c.Write()
		go c.Read()
		return
	}
	// Close an expired decision window before admitting recovered eligibility.
	// Recovery cannot join a choice set whose original cutoff already passed.
	l.reconcilePowerupWindowLocked(&e)
	delete(l.reservations, a.id)
	a.timer.Stop()
	if l.emptyTimer != nil {
		l.emptyTimer.Stop()
		l.emptyTimer = nil
	}
	l.clearIdleLocked()
	returning := a.previous != nil
	var present uint64
	if returning {
		a.previous.stopTimers()
		present = a.previous.present
		p := l.players[a.id]
		p.Connected, p.Name, p.Away = true, a.name, false
	} else {
		l.nextMember++
		present = l.nextMember
		l.players[a.id] = &Player{Name: a.name, Connected: true, Color: l.playerColorLocked(), Powerups: make([]bool, len(*l.conf.Powerups))}
		l.resetReadyLocked()
	}
	l.leases[a.id] = &playerLease{client: c, generation: a.generation, present: present}
	previousAdmin := l.admin
	l.selectAdminLocked()
	if previousAdmin != l.admin && l.powerStart != nil {
		l.cancelStartLocked(&e)
	}
	l.reconcilePowerupWindowLocked(&e)
	if !l.hub.RegisterClient(c) {
		e.close(c)
	} else {
		if l.active && time.Now().Before(l.deadline) {
			l.enterRoundLocked(a.id, l.players[a.id])
		} else if l.totalResults[a.id] != nil {
			l.rememberCompetitorLocked(a.id, l.players[a.id])
		}
		l.broadcastLocked(&e, models.ResponseBase{Status: "OK", Type: "JOINED_LOBBY", Payload: models.ResponsePayload{Lobby: l.snapshotLocked(), User: a.id}})
		if returning {
			l.sendLocked(&e, c, models.ResponseBase{Status: "OK", Type: "REJOIN_ROUND", Payload: l.resyncLocked()})
		}
		l.maybeFinishLocked(&e)
	}
	l.launchPowerupStartLocked(&e)
	l.publishSpectatorsLocked(&e)
	l.mu.Unlock()
	l.applyEffects(e)
	go c.Write()
	go c.Read()
}

func (l *Lobby) ownsLocked(c *websocket.Client) bool {
	lease := l.leases[c.ID]
	if l.closed || lease == nil || lease.client != c {
		return false
	}
	return l.isSpectatorLocked(c.ID) || (l.players[c.ID] != nil && l.players[c.ID].Connected)
}

// Invalidate and enqueue feedback in the same transaction, before any newer
// start can begin. Superseded provider completions must not send another error.
func (l *Lobby) cancelStartLocked(e *lobbyEffects) {
	hadPowerStart := l.powerStart != nil
	wasStarting := l.starting
	l.powerStart = nil
	if l.startCancel != nil {
		l.startCancel()
		l.startCancel = nil
	}
	initiator := l.startInitiator
	l.startInitiator = nil
	if l.starting {
		l.generation++ // invalidates any in-flight completion
		l.starting = false
		if initiator != nil && l.ownsLocked(initiator) && !initiator.Closed() {
			l.errorLocked(e, initiator, "start", "START_CANCELLED")
		}
	}
	if hadPowerStart || wasStarting {
		l.broadcastPowerupLocked(e)
	}
}

func (l *Lobby) selectAdminLocked() {
	if p := l.players[l.creator]; p != nil && p.Connected && l.liveLeaseLocked(l.creator) {
		l.admin = l.creator
		return
	}
	if p := l.players[l.admin]; p != nil && p.Connected && l.liveLeaseLocked(l.admin) {
		return
	}
	l.admin = ""
	var oldest uint64
	for id, p := range l.players {
		if !p.Connected || !l.liveLeaseLocked(id) {
			continue
		}
		order := l.leases[id].present
		if l.admin == "" || order < oldest || (order == oldest && id < l.admin) {
			l.admin = id
			oldest = order
		}
	}
}

func (l *Lobby) liveClientLocked(id string) *websocket.Client {
	lease := l.leases[id]
	if lease == nil || lease.client == nil || lease.client.Closed() {
		return nil
	}
	return lease.client
}

func (l *Lobby) liveLeaseLocked(id string) bool {
	return l.liveClientLocked(id) != nil
}

func (lease *playerLease) stopTimers() {
	if lease.grace != nil {
		lease.grace.Stop()
	}
	if lease.seatTimer != nil {
		lease.seatTimer.Stop()
	}
}

func (l *Lobby) clientLost(c *websocket.Client) {
	var e lobbyEffects
	l.mu.Lock()
	if l.ownsLocked(c) {
		if l.isSpectatorLocked(c.ID) {
			l.leaveSpectatorLocked(&e, c, false)
		} else {
			l.retainSeatLocked(&e, c, false)
		}
	}
	l.mu.Unlock()
	l.applyEffects(e)
}

// Both exits preserve the exact match membership. A deliberate exit stops
// holding up round completion immediately; a network loss gets a short grace.
func (l *Lobby) retainSeatLocked(e *lobbyEffects, c *websocket.Client, away bool) {
	if away || l.matchInProgressLocked() || l.startInitiator == c || !l.players[c.ID].Ready {
		l.cancelStartLocked(e)
	}
	l.reconcilePowerupWindowLocked(e)
	l.hub.UnregisterClient(c)
	p := l.players[c.ID]
	p.Connected, p.Away = false, away
	if away || l.matchInProgressLocked() {
		p.Ready = false
	}
	id := c.ID
	lease := l.leases[id]
	lease.client = nil
	now := time.Now()
	lease.expires = now.Add(returnWindow)
	if away {
		e.closeWith(c, ws.CloseNormalClosure, "Left lobby with a returnable seat")
	} else if l.phase == PhasePlaying {
		lease.blocksUntil = now.Add(reconnectGrace)
		lease.grace = time.AfterFunc(time.Until(lease.blocksUntil), func() {
			var effects lobbyEffects
			l.mu.Lock()
			if l.leases[id] == lease {
				l.maybeFinishLocked(&effects)
			}
			l.mu.Unlock()
			l.applyEffects(effects)
		})
	}
	l.scheduleSeatExpiryLocked(id, lease)
	l.selectAdminLocked()
	l.updateIdleLocked()
	l.reconcilePowerupWindowLocked(e)
	l.broadcastLocked(e, models.ResponseBase{Status: "OK", Type: "LEFT_LOBBY", Payload: models.ResponsePayload{User: c.ID, Lobby: l.snapshotLocked()}})
	l.maybeFinishLocked(e)
	l.publishSpectatorsLocked(e)
}

func (l *Lobby) scheduleSeatExpiryLocked(id string, lease *playerLease) {
	if lease.seatTimer != nil {
		lease.seatTimer.Stop()
	}
	lease.seatTimer = time.AfterFunc(time.Until(lease.expires), func() {
		var e lobbyEffects
		l.mu.Lock()
		if !l.closed && l.leases[id] == lease && lease.client == nil && l.seatExpiredLocked(id, lease, time.Now()) {
			if l.isSpectatorLocked(id) {
				l.removeSpectatorLocked(id)
			} else {
				l.removeMemberLocked(&e, id)
				l.afterRemovalLocked(&e, id)
			}
		}
		l.mu.Unlock()
		l.applyEffects(e)
	})
}

func (l *Lobby) removeMemberLocked(e *lobbyEffects, id string) {
	l.removePowerupMemberLocked(e, id)
	if lease := l.leases[id]; lease != nil {
		lease.stopTimers()
	}
	if pending := l.reservations[id]; pending != nil {
		pending.timer.Stop()
		delete(l.reservations, id)
	}
	delete(l.players, id)
	delete(l.leases, id)
}

func (l *Lobby) leaveLocked(e *lobbyEffects, c *websocket.Client) {
	l.cancelStartLocked(e)
	l.reconcilePowerupWindowLocked(e)
	l.hub.UnregisterClient(c)
	l.removeMemberLocked(e, c.ID)
	l.resetReadyLocked()
	e.closeWith(c, ws.CloseNormalClosure, "Left lobby")
	l.afterRemovalLocked(e, c.ID)
}

func (l *Lobby) maybeFinishLocked(e *lobbyEffects) {
	if !l.closed && l.active && l.allFinishedLocked() {
		l.finalizeLocked(e, l.roundGen)
	}
}

func (l *Lobby) afterRemovalLocked(e *lobbyEffects, id string) {
	l.selectAdminLocked()
	l.reconcilePowerupWindowLocked(e)
	l.broadcastPowerupLocked(e)
	l.broadcastLocked(e, models.ResponseBase{Status: "OK", Type: "LEFT_LOBBY", Payload: models.ResponsePayload{User: id, Lobby: l.snapshotLocked()}})
	if len(l.players) == 0 && len(l.spectators) == 0 && len(l.reservations) == 0 {
		l.closeLocked(e)
		return
	}
	if len(l.players) == 0 && l.matchInProgressLocked() && len(l.spectators) > 0 {
		l.endMatchEarlyLocked(e)
		return
	}
	l.publishPromotionsLocked(e)
	l.updateIdleLocked()
	l.maybeFinishLocked(e)
	l.publishSpectatorsLocked(e)
}

func (l *Lobby) clearIdleLocked() {
	if l.idleTimer != nil {
		l.idleTimer.Stop()
		l.idleTimer = nil
	}
	l.idleDeadline = time.Time{}
}

func (l *Lobby) updateIdleLocked() {
	if l.admin != "" || l.idleTimer != nil {
		return
	}
	deadline := time.Now().Add(returnWindow)
	l.idleDeadline = deadline
	l.idleTimer = time.AfterFunc(time.Until(deadline), func() {
		var e lobbyEffects
		l.mu.Lock()
		if l.idleDeadline == deadline {
			l.closeLocked(&e)
		}
		l.mu.Unlock()
		l.applyEffects(e)
	})
}

func (l *Lobby) expireEmpty() {
	var e lobbyEffects
	l.mu.Lock()
	if l.emptyTimer != nil {
		// The initial wait is spent. Pending admissions now own the empty
		// lobby's lifetime; the last Cancel must be able to close it.
		l.emptyTimer = nil
		if len(l.players) == 0 && len(l.spectators) == 0 && len(l.reservations) == 0 {
			l.closeLocked(&e)
		}
	}
	l.mu.Unlock()
	l.applyEffects(e)
}

func (l *Lobby) closeLocked(e *lobbyEffects) {
	if l.closed {
		return
	}
	l.closed = true
	l.stopPowerupWindowLocked()
	l.cancelStartLocked(e)
	if l.roundTimer != nil {
		l.roundTimer.Stop()
	}
	if l.emptyTimer != nil {
		l.emptyTimer.Stop()
		l.emptyTimer = nil
	}
	l.clearIdleLocked()
	for _, lease := range l.leases {
		lease.stopTimers()
	}
	for _, a := range l.reservations {
		a.timer.Stop()
	}
	clear(l.reservations)
	e.closeLobby = true
}
