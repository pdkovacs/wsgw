package httpadapter

import (
	"bytes"
	"context"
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

// fakeWsgw records the pushes by connection id. It answers 500 to those for the connections in failing.
type fakeWsgw struct {
	failing map[string]bool

	mux    sync.Mutex
	pushes map[string]dto.E2EMessage
}

func (f *fakeWsgw) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	connId := path.Base(r.URL.Path)
	var message dto.E2EMessage
	if err := json.NewDecoder(r.Body).Decode(&message); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.mux.Lock()
	f.pushes[connId] = message
	f.mux.Unlock()
	if f.failing[connId] {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func connIdOf(user string) string { return "conn-of-" + user }

// newTestApp returns the message endpoints of the app, with one connection for each user, and the wsgw that they push to.
func newTestApp(t *testing.T, users []string, failingUsers ...string) (http.Handler, *fakeWsgw) {
	t.Helper()
	wsgw := &fakeWsgw{failing: map[string]bool{}, pushes: map[string]dto.E2EMessage{}}
	for _, user := range failingUsers {
		wsgw.failing[connIdOf(user)] = true
	}
	server := httptest.NewServer(wsgw)
	t.Cleanup(server.Close)

	connections, err := conntrack.NewWsgwConnectionTracker(context.Background(), config.ConnectionTrackingConfig{Type: config.ConnectionTrackingInMemory})
	require.NoError(t, err)
	for _, user := range users {
		require.NoError(t, connections.AddConnection(context.Background(), user, connIdOf(user)))
	}

	handler := newAPIHandler(server.URL, connections, 16)
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.POST("/message", handler.messageHandler())
	engine.POST("/messages-in-bulk", handler.pushInBulk())
	return engine, wsgw
}

func post(t *testing.T, app http.Handler, endpoint string, body any) *httptest.ResponseRecorder {
	t.Helper()
	bodyAsJson, err := json.Marshal(body)
	require.NoError(t, err)
	recorder := httptest.NewRecorder()
	app.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, endpoint, bytes.NewReader(bodyAsJson)))
	return recorder
}

func testUsers(count int) []string {
	users := make([]string, count)
	for i := range users {
		users[i] = fmt.Sprintf("user%d", i)
	}
	return users
}

func TestEachRecipientGetsItsOwnMessage(t *testing.T) {
	users := testUsers(500)
	app, wsgw := newTestApp(t, users)

	response := post(t, app, "/message", dto.E2EMessage{Id: "m", Recipients: users, Data: "hello"})

	require.Equal(t, http.StatusNoContent, response.Code)
	require.Len(t, wsgw.pushes, len(users))
	for _, user := range users {
		push := wsgw.pushes[connIdOf(user)]
		require.Equal(t, connIdOf(user), push.Destination)
		require.Equal(t, []string{user}, push.Recipients)
		require.Equal(t, "hello", push.Data)
	}
}

func TestEveryFailedPushIsReported(t *testing.T) {
	users := testUsers(500)
	app, _ := newTestApp(t, users, users...)

	response := post(t, app, "/message", dto.E2EMessage{Id: "m", Recipients: users})

	require.Equal(t, http.StatusInternalServerError, response.Code)
	var errs string
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &errs))
	require.Len(t, strings.Split(errs, "\n"), len(users))
}

func TestBulkFailsIfAnyOfItsMessagesFails(t *testing.T) {
	app, _ := newTestApp(t, []string{"bad", "good"}, "bad")

	response := post(t, app, "/messages-in-bulk", []dto.E2EMessage{
		{Id: "m1", Recipients: []string{"bad"}},
		{Id: "m2", Recipients: []string{"good"}},
	})

	require.Equal(t, http.StatusInternalServerError, response.Code)
}
