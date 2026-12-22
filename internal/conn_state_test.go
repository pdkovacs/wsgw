package wsgw

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// errOpenedTooLate is only for a connection that a push gave up waiting for.
func TestOpenAfterAPushGaveUp(t *testing.T) {
	state := newConnState()
	require.True(t, state.giveUpOpening())

	_, err := state.open()

	require.ErrorIs(t, err, errOpenedTooLate)
	require.Equal(t, phaseAwaitingTermination, state.current())
}

func TestOpenTwice(t *testing.T) {
	state := newConnState()
	_, err := state.open()
	require.NoError(t, err)

	_, err = state.open()

	require.Error(t, err)
	require.NotErrorIs(t, err, errOpenedTooLate)
	require.Equal(t, phaseOpen, state.current())
}

func TestOpenAfterTheEnd(t *testing.T) {
	state := newConnState()
	state.end()

	_, err := state.open()

	require.Error(t, err)
	require.NotErrorIs(t, err, errOpenedTooLate)
	require.Equal(t, phaseGone, state.current())
}
