package game

import (
	"sort"
	"time"
	"unicode/utf8"
)

type directoryAvatar struct {
	Initial string `json:"initial"`
	Color   string `json:"color"`
}

// LobbySummary contains only the fields used to discover a room. Retained is
// specific to the authenticated caller and is omitted from public responses.
type LobbySummary struct {
	CCList           []string          `json:"ccList"`
	RoundTime        int               `json:"roundTime"`
	Avatars          []directoryAvatar `json:"avatars,omitempty"`
	ID               string            `json:"ID"`
	Name             string            `json:"name"`
	HostName         string            `json:"hostName,omitempty"`
	Phase            string            `json:"phase"`
	CurrentRound     int               `json:"currentRound"`
	NumRounds        int               `json:"numRounds"`
	Connected        int               `json:"connected"`
	Occupied         int               `json:"occupied"`
	MaxPlayers       int               `json:"maxPlayers"`
	Starting         bool              `json:"starting,omitempty"`
	OpenToNew        bool              `json:"openToNew"`
	OpenToSpectators bool              `json:"openToSpectators,omitempty"`
	Retained         bool              `json:"retained,omitempty"`
	Spectating       bool              `json:"spectating,omitempty"`
}

func (l *Lobby) summary(caller string) (LobbySummary, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.closed || l.idleExpiredLocked(now) {
		return LobbySummary{}, false
	}
	occupied := l.occupiedSeatsLocked()
	s := LobbySummary{
		CCList: append([]string{}, l.conf.CCList...), RoundTime: l.conf.RoundTime,
		ID: l.id, Name: l.conf.Name, Phase: l.phase, CurrentRound: l.round, NumRounds: l.conf.NumRounds,
		Occupied: occupied, MaxPlayers: l.conf.MaxPlayers, Starting: l.starting,
		OpenToNew:        !l.starting && l.newPlayerStatusLocked(occupied) == "OK",
		OpenToSpectators: l.canOfferSpectatingLocked() && l.occupiedSpectatorsLocked() < maxSpectators,
	}
	if host := l.players[l.admin]; host != nil {
		s.HostName = host.Name
	}
	ids := make([]string, 0, len(l.players))
	for id, p := range l.players {
		if p.Connected {
			ids = append(ids, id)
		}
	}
	s.Connected = len(ids)
	// Stable between polls, without exposing membership IDs or guest names.
	sort.Strings(ids)
	for _, id := range ids[:min(3, len(ids))] {
		p := l.players[id]
		initial, _ := utf8.DecodeRuneInString(p.Name)
		s.Avatars = append(s.Avatars, directoryAvatar{string(initial), p.Color})
	}
	if lease := l.leases[caller]; caller != "" && lease != nil {
		s.Retained = !l.seatExpiredLocked(caller, lease, now)
		s.Spectating = s.Retained && l.isSpectatorLocked(caller)
	}
	return s, true
}

func LobbyDirectory(caller string) map[string]LobbySummary {
	lobbies := registeredLobbies()
	out := make(map[string]LobbySummary, len(lobbies))
	for _, l := range lobbies {
		if row, ok := l.summary(caller); ok {
			out[row.ID] = row
		}
	}
	return out
}

func FindLobbySummary(code string) (LobbySummary, bool) {
	if l := lookupLobby(code); l != nil {
		return l.summary("")
	}
	return LobbySummary{}, false
}
