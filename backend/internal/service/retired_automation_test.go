package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRetiredCreditEmailProviderDoesNotStartOrConnect(t *testing.T) {
	worker := ProvideAutoCreditEmailWorker()
	worker.Start()
	require.Nil(t, worker.repo)
	require.Nil(t, worker.sender)
	require.Nil(t, worker.cancel)
	require.Nil(t, worker.done)
	worker.Stop()
}
