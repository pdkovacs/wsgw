package httpadapter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
	"wsgw/test/e2e/app/internal/config"
	"wsgw/test/e2e/app/internal/conntrack"
	"wsgw/test/e2e/app/pgks/dto"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestEachDeviceGetsItsUsersMessagesExactlyOnce(t *testing.T) {
	users := testUsers(36)
	app, gateway := newTestApp(t, users)
	messages := []dto.E2EMessage{
		{Id: "m1", Data: "first", Recipients: users[:24]},
		{Id: "m2", Data: "second", Recipients: users[12:]},
	}
	for _, msg := range messages {
		response := post(t, app, "/message", msg)
		require.Equal(t, http.StatusNoContent, response.Code)
	}

	// The middle 12 users should receive both messages on both devices.
	want := make(map[string][]string)
	for _, msg := range messages {
		for _, user := range msg.Recipients {
			for _, device := range devices(user) {
				want[device] = append(want[device], msg.Data)
			}
		}
	}

	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	require.Len(t, gateway.pushes, len(want))
	for _, user := range users {
		for _, device := range devices(user) {
			var texts []string
			for _, push := range gateway.pushes[device] {
				require.Equal(t, device, push.Destination)
				require.Equal(t, []string{user}, push.Recipients, "push to %s", device)
				require.NotEmpty(t, push.SentAt)
				texts = append(texts, push.Data)
			}
			require.ElementsMatch(t, want[device], texts, "pushes to %s", device)
		}
	}
}

func TestEveryFailedPushIsReported(t *testing.T) {
	users := testUsers(24)
	var failing []string
	for _, user := range users {
		failing = append(failing, user+"-tablet")
	}
	app, _ := newTestApp(t, users, failing...)

	response := post(t, app, "/message", dto.E2EMessage{Id: "m1", Recipients: users})

	require.Equal(t, http.StatusInternalServerError, response.Code)
	var errs string
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &errs))
	failures := strings.Split(errs, "\n")
	require.Len(t, failures, len(failing))
	for _, failure := range failures {
		require.Contains(t, failure, "502")
	}
}

func TestBulkFailsIfAnyOfItsMessagesFails(t *testing.T) {
	app, gateway := newTestApp(t, []string{"alice", "bob"}, "alice-tablet")

	response := post(t, app, "/messages-in-bulk", []dto.E2EMessage{
		{Id: "m1", Recipients: []string{"alice"}},
		{Id: "m2", Recipients: []string{"bob"}},
	})

	require.Equal(t, http.StatusInternalServerError, response.Code)
	require.Contains(t, response.Body.String(), "502")
	// A later successful message must still be sent and must not mask the failure.
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	for _, device := range devices("bob") {
		require.Len(t, gateway.pushes[device], 1)
		require.Equal(t, "m2", gateway.pushes[device][0].Id)
	}
}

type fakeGateway struct {
	failing map[string]bool
	mu      sync.Mutex
	pushes  map[string][]dto.E2EMessage
}

func (g *fakeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	device := path.Base(r.URL.Path)
	var msg dto.E2EMessage
	if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	// Key by the actual HTTP target, independently of the destination in the body.
	g.mu.Lock()
	g.pushes[device] = append(g.pushes[device], msg)
	g.mu.Unlock()
	if g.failing[device] {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func newTestApp(t *testing.T, users []string, failingDevices ...string) (http.Handler, *fakeGateway) {
	t.Helper()
	gateway := &fakeGateway{failing: make(map[string]bool), pushes: make(map[string][]dto.E2EMessage)}
	for _, device := range failingDevices {
		gateway.failing[device] = true
	}
	server := httptest.NewServer(gateway)
	t.Cleanup(server.Close)

	connections, err := conntrack.NewWsgwConnectionTracker(t.Context(), config.ConnectionTrackingConfig{Type: config.ConnectionTrackingInMemory})
	require.NoError(t, err)
	for _, user := range users {
		for _, device := range devices(user) {
			require.NoError(t, connections.AddConnection(t.Context(), user, device))
		}
	}
	handler := newAPIHandler(server.URL, connections, 16)
	engine := gin.New()
	engine.POST("/message", handler.messageHandler())
	engine.POST("/messages-in-bulk", handler.pushInBulk())
	return engine, gateway
}

func post(t *testing.T, app http.Handler, endpoint string, body any) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	response := httptest.NewRecorder()
	app.ServeHTTP(response, httptest.NewRequest(http.MethodPost, endpoint, bytes.NewReader(data)))
	return response
}

func devices(user string) []string {
	return []string{user + "-phone", user + "-tablet"}
}

func testUsers(count int) []string {
	users := make([]string, count)
	for i := range users {
		users[i] = fmt.Sprintf("user-%d", i)
	}
	return users
}
