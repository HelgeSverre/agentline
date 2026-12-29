package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/HelgeSverre/agentline/internal/model"
	"github.com/HelgeSverre/agentline/internal/store"
	"github.com/HelgeSverre/agentline/web"
	"github.com/starfederation/datastar-go/datastar"
)

const inspectKeepalive = 25 * time.Second

type inspectConnection struct {
	State string
	Label string
}

type inspectFacts struct {
	StatusLabel         string
	ParticipantsSummary string
	MessageCount        int
	ExpiresAt           time.Time
}

type inspectMessageView struct {
	model.Message
	RecipientLabel string
}

type inspectPageData struct {
	Room       model.Room
	Connection inspectConnection
	Facts      inspectFacts
	Messages   []inspectMessageView
	EventsURL  string
}

type inspectErrorData struct {
	Code    string
	Title   string
	Message string
}

type joinPageData struct {
	InstallCommand string
	JoinCommand    string
}

var inspectTemplates = template.Must(template.New("inspect").Funcs(template.FuncMap{
	"time": inspectTime,
}).Parse(string(web.InspectHTML)))

var joinTemplate = template.Must(template.New("join").Parse(string(web.JoinHTML)))

func inspectStatus(status model.RoomStatus) string {
	switch status {
	case "waiting_for_peer":
		return "Waiting for peer"
	case "done":
		return "Ended"
	default:
		return "Active"
	}
}

func inspectConnectionFor(status model.RoomStatus) inspectConnection {
	if status == "done" {
		return inspectConnection{State: "ended", Label: "Ended"}
	}
	return inspectConnection{State: "live", Label: "Live"}
}

func inspectTime(value time.Time) string {
	return value.UTC().Format("Jan 2, 2006, 15:04 UTC")
}

func buildInspectFacts(room model.Room, participants []model.Participant, messageCount int) inspectFacts {
	names := make([]string, 0, len(participants))
	for _, p := range participants {
		names = append(names, p.Name)
	}
	summary := "None"
	if len(names) > 0 {
		if room.MaxParticipants != nil {
			summary = fmt.Sprintf("%s (%d/%d)", strings.Join(names, ", "), len(names), *room.MaxParticipants)
		} else {
			summary = fmt.Sprintf("%s (%d)", strings.Join(names, ", "), len(names))
		}
	}
	return inspectFacts{
		StatusLabel:         inspectStatus(room.Status),
		ParticipantsSummary: summary,
		MessageCount:        messageCount,
		ExpiresAt:           room.ExpiresAt,
	}
}

func buildInspectMessages(messages []model.Message, participants []model.Participant) []inspectMessageView {
	names := make(map[string]string, len(participants))
	for _, p := range participants {
		names[p.ID] = p.Name
	}
	views := make([]inspectMessageView, 0, len(messages))
	for _, m := range messages {
		label := ""
		if m.To != "" {
			if name, ok := names[m.To]; ok {
				label = name
			} else {
				label = m.To
			}
		}
		views = append(views, inspectMessageView{Message: m, RecipientLabel: label})
	}
	return views
}

func (h *handler) loadInspectState(ctx context.Context, token string) (model.Room, []model.Participant, []model.Message, error) {
	room, messages, err := h.store.Inspect(ctx, token)
	if err != nil {
		return model.Room{}, nil, nil, err
	}
	participants, err := h.store.Participants(ctx, room.ID)
	if err != nil {
		return model.Room{}, nil, nil, err
	}
	return room, participants, messages, nil
}

func (h *handler) inspectPage(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	room, participants, messages, err := h.loadInspectState(r.Context(), token)
	if err != nil {
		h.inspectError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	inspectHeaders(w)
	data := inspectPageData{
		Room:       room,
		Connection: inspectConnectionFor(room.Status),
		Facts:      buildInspectFacts(room, participants, len(messages)),
		Messages:   buildInspectMessages(messages, participants),
		EventsURL:  "/inspect/" + token + "/events",
	}
	if err := inspectTemplates.ExecuteTemplate(w, "page", data); err != nil {
		h.fail(w, err)
	}
}

func (h *handler) inspectError(w http.ResponseWriter, r *http.Request, err error) {
	if !strings.Contains(r.Header.Get("Accept"), "text/html") {
		h.fail(w, err)
		return
	}
	inspectHeaders(w)
	status := http.StatusInternalServerError
	data := inspectErrorData{Code: "Error", Title: "Could not open room", Message: "The relay could not load this transcript right now."}
	switch {
	case errors.Is(err, store.ErrInspectInvalid), errors.Is(err, store.ErrRoomNotFound):
		status = http.StatusNotFound
		data = inspectErrorData{Code: "404 · Not found", Title: "Inspection link not found", Message: "This inspection link does not match an active room. It may have been mistyped or already cleaned up after expiry."}
	case errors.Is(err, store.ErrRoomExpired):
		status = http.StatusGone
		data = inspectErrorData{Code: "410 · Expired", Title: "This room has expired", Message: "Temporary Agentline rooms become inaccessible once their lifetime elapses."}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = inspectTemplates.ExecuteTemplate(w, "error", data)
}

func (h *handler) inspectCSS(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(web.InspectCSS)
}

func (h *handler) inspectEvents(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	room, participants, messages, err := h.loadInspectState(r.Context(), token)
	if err != nil {
		h.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	inspectHeaders(w)
	stream := datastar.NewSSE(w, r)

	keepalive := time.NewTicker(inspectKeepalive)
	defer keepalive.Stop()

	seenSequence := int64(0)
	var lastStatus model.RoomStatus
	lastParticipants := -1
	lastMessages := -1
	firstSnapshot := true

	for {
		updates, unsubscribe := h.subscribe(room.ID)
		updatedRoom, updatedParticipants, updatedMessages, err := h.loadInspectState(r.Context(), token)
		if err != nil {
			unsubscribe()
			if errors.Is(err, store.ErrRoomExpired) {
				_ = h.inspectExpired(stream, room, participants, len(messages))
			}
			return
		}
		if firstSnapshot {
			err = h.inspectSnapshot(stream, updatedRoom, updatedParticipants, updatedMessages)
			firstSnapshot = false
		} else {
			factsChanged := updatedRoom.Status != lastStatus ||
				len(updatedParticipants) != lastParticipants ||
				len(updatedMessages) != lastMessages
			err = h.inspectChanges(stream, updatedRoom, updatedParticipants, updatedMessages, seenSequence, factsChanged)
		}
		if err != nil {
			unsubscribe()
			return
		}
		room, participants, messages = updatedRoom, updatedParticipants, updatedMessages
		seenSequence = lastSequence(messages)
		lastStatus = room.Status
		lastParticipants = len(participants)
		lastMessages = len(messages)
		if room.Status == "done" {
			unsubscribe()
			return
		}

		// Wait until a room event arrives, keeping the SSE connection alive
		// without re-reading the full message log on every keepalive tick.
	waitLoop:
		for {
			select {
			case <-updates:
				unsubscribe()
				break waitLoop
			case <-keepalive.C:
				if _, err := h.store.GetRoom(r.Context(), room.ID); err != nil {
					unsubscribe()
					if errors.Is(err, store.ErrRoomExpired) {
						_ = h.inspectExpired(stream, room, participants, len(messages))
					}
					return
				}
				if err := stream.Send(datastar.EventTypePatchSignals, []string{"signals {}"}); err != nil {
					unsubscribe()
					return
				}
			case <-r.Context().Done():
				unsubscribe()
				return
			}
		}
	}
}

func inspectHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Robots-Tag", "noindex, noarchive")
}

func (h *handler) inspectSnapshot(stream *datastar.ServerSentEventGenerator, room model.Room, participants []model.Participant, messages []model.Message) error {
	conn, err := inspectHTML("connection", inspectConnectionFor(room.Status))
	if err != nil {
		return err
	}
	facts, err := inspectHTML("facts", buildInspectFacts(room, participants, len(messages)))
	if err != nil {
		return err
	}
	transcript, err := inspectHTML("messages", buildInspectMessages(messages, participants))
	if err != nil {
		return err
	}
	if err := writeDatastarPatch(stream, "#connection-pill", datastar.ElementPatchModeOuter, conn); err != nil {
		return err
	}
	if err := writeDatastarPatch(stream, "#room-facts", datastar.ElementPatchModeOuter, facts); err != nil {
		return err
	}
	return writeDatastarPatch(stream, "#messages-area", datastar.ElementPatchModeOuter, transcript)
}

func (h *handler) inspectChanges(stream *datastar.ServerSentEventGenerator, room model.Room, participants []model.Participant, messages []model.Message, after int64, factsChanged bool) error {
	views := buildInspectMessages(messages, participants)
	for _, view := range views {
		if view.Sequence <= after {
			continue
		}
		html, err := inspectHTML("message", view)
		if err != nil {
			return err
		}
		if err := writeDatastarPatch(stream, "#messages", datastar.ElementPatchModeAppend, html); err != nil {
			return err
		}
	}
	if factsChanged {
		facts, err := inspectHTML("facts", buildInspectFacts(room, participants, len(messages)))
		if err != nil {
			return err
		}
		if err := writeDatastarPatch(stream, "#room-facts", datastar.ElementPatchModeOuter, facts); err != nil {
			return err
		}
	}
	if room.Status == "done" {
		conn, err := inspectHTML("connection", inspectConnectionFor(room.Status))
		if err != nil {
			return err
		}
		return writeDatastarPatch(stream, "#connection-pill", datastar.ElementPatchModeOuter, conn)
	}
	return nil
}

func (h *handler) inspectExpired(stream *datastar.ServerSentEventGenerator, room model.Room, participants []model.Participant, messageCount int) error {
	conn, err := inspectHTML("connection", inspectConnection{State: "expired", Label: "Expired"})
	if err != nil {
		return err
	}
	facts := buildInspectFacts(room, participants, messageCount)
	facts.StatusLabel = "Expired"
	factsHTML, err := inspectHTML("facts", facts)
	if err != nil {
		return err
	}
	if err := writeDatastarPatch(stream, "#room-facts", datastar.ElementPatchModeOuter, factsHTML); err != nil {
		return err
	}
	return writeDatastarPatch(stream, "#connection-pill", datastar.ElementPatchModeOuter, conn)
}

func inspectHTML(name string, value any) (string, error) {
	var out bytes.Buffer
	if err := inspectTemplates.ExecuteTemplate(&out, name, value); err != nil {
		return "", err
	}
	return out.String(), nil
}

func writeDatastarPatch(stream *datastar.ServerSentEventGenerator, selector string, mode datastar.ElementPatchMode, html string) error {
	return stream.PatchElements(html, datastar.WithSelector(selector), datastar.WithMode(mode))
}

func lastSequence(messages []model.Message) int64 {
	if len(messages) == 0 {
		return 0
	}
	return messages[len(messages)-1].Sequence
}
