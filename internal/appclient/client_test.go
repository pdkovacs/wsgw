package appclient

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A timeout of the HTTP client's own would override a longer one that Send is called with.
func TestThePooledClientHasNoTimeoutOfItsOwn(t *testing.T) {
	client, err := NewPooled("http://app", 1)
	require.NoError(t, err)
	assert.Zero(t, client.httpClient.Timeout)
}
