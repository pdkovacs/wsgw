package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"wsgw/internal/contract"
	"wsgw/test/e2e/app/pgks/dto"
	"wsgw/test/e2e/app/pgks/security"
	"wsgw/test/e2e/driver/internal/config"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

// fakeBackend is the gateway and the app in one: it delivers the messages to the users' open connections.
type fakeBackend struct {
	mux         sync.Mutex
	connections map[string]*websocket.Conn
	opened      int
	refuse      bool
}

func (f *fakeBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != contract.ConnectPath {
		f.send(w, r)
		return
	}
	user, _, _ := r.BasicAuth()
	f.mux.Lock()
	refuse := f.refuse
	f.opened++
	w.Header().Set(contract.ConnectionIDHeaderKey, fmt.Sprintf("%s-%d", user, f.opened))
	f.mux.Unlock()
	if refuse {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	f.mux.Lock()
	f.connections[user] = conn
	f.mux.Unlock()
	_, _, _ = conn.Read(context.Background())
}

func (f *fakeBackend) send(w http.ResponseWriter, r *http.Request) {
	var messages []dto.E2EMessage
	if err := json.NewDecoder(r.Body).Decode(&messages); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.mux.Lock()
	defer f.mux.Unlock()
	for _, message := range messages {
		conn, connected := f.connections[message.Recipients[0]]
		if !connected {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		asJson, _ := json.Marshal(message)
		_ = conn.Write(context.Background(), websocket.MessageText, asJson)
	}
	w.WriteHeader(http.StatusNoContent)
}

// drop ends the user's connection without a close frame, as if the gateway had crashed.
func (f *fakeBackend) drop(user string) {
	f.mux.Lock()
	defer f.mux.Unlock()
	_ = f.connections[user].CloseNow()
	delete(f.connections, user)
}

func (f *fakeBackend) setRefuse(refuse bool) {
	f.mux.Lock()
	defer f.mux.Unlock()
	f.refuse = refuse
}

func newFakeBackend(t *testing.T) (*fakeBackend, config.Config) {
	backend := &fakeBackend{connections: map[string]*websocket.Conn{}}
	server := httptest.NewServer(backend)
	t.Cleanup(server.Close)
	return backend, config.Config{
		WsgwUri:             strings.TrimPrefix(server.URL, "http://"),
		AppServiceUrl:       server.URL,
		PasswordCredentials: []security.PasswordCredentials{{Username: "user1"}, {Username: "user2"}, {Username: "user3"}},
	}
}

func TestContinuousRunReportsALostConnection(t *testing.T) {
	backend, conf := newFakeBackend(t)
	time.AfterFunc(500*time.Millisecond, func() {
		backend.setRefuse(true)
		backend.drop("user2")
	})
	time.AfterFunc(time.Second, func() { backend.setRefuse(false) })

	report, err := newContinuousRun(conf, 2, 4*time.Second, 50*time.Millisecond).run(context.Background())
	require.NoError(t, err)

	connections := map[string][]*connectionRecord{}
	for _, connection := range report.Connections {
		connections[connection.User] = append(connections[connection.User], connection)
	}
	require.Len(t, connections, 2, "only the first two users were asked for")
	require.Len(t, connections["user1"], 1)
	require.Nil(t, connections["user1"][0].EndedAt)

	require.Len(t, connections["user2"], 2)
	lost, back := connections["user2"][0], connections["user2"][1]
	require.NotNil(t, lost.EndedAt)
	require.NotEmpty(t, lost.EndReason)
	require.NotEmpty(t, lost.ConnectionId)
	require.NotEqual(t, lost.ConnectionId, back.ConnectionId)
	require.Positive(t, back.FailedAttempts)
	require.Nil(t, back.EndedAt)

	undelivered := 0
	for _, message := range report.Messages {
		if message.DeliveredAt != nil {
			require.Equal(t, 1, message.Deliveries)
			continue
		}
		undelivered++
		require.Equal(t, "user2", message.User)
		require.Less(t, message.SentAt, back.OpenedAt)
	}
	require.Positive(t, undelivered)
	require.Greater(t, len(report.Messages), 100)
}

func TestContinuousRunFailsIfAClientCantConnectAtTheStart(t *testing.T) {
	backend, conf := newFakeBackend(t)
	backend.setRefuse(true)

	_, err := newContinuousRun(conf, 2, time.Minute, time.Second).run(context.Background())

	require.ErrorContains(t, err, "503")
}
