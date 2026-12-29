package tx_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cosmos/cosmos-sdk/client"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/cosmos/cosmos-sdk/x/auth/tx"
)

// searchingNode is a node whose tx searches last until release is closed.
type searchingNode struct {
	client.CometRPC
	searches *atomic.Int64
	release  chan struct{}
}

func (n searchingNode) TxSearch(context.Context, string, bool, *int, *int, string) (*coretypes.ResultTxSearch, error) {
	n.searches.Add(1)
	<-n.release
	return &coretypes.ResultTxSearch{}, nil
}

func TestGetTxsEventBoundsSearches(t *testing.T) {
	node := searchingNode{searches: new(atomic.Int64), release: make(chan struct{})}
	srv := tx.NewTxServer(client.Context{}.WithClient(node), nil, nil)
	search := func(query string) error {
		_, err := srv.GetTxsEvent(context.Background(), &txtypes.GetTxsEventRequest{Query: query})
		return err
	}

	// each query is asked twice, the second caller shares the first's search
	errs := make(chan error)
	for i := range tx.MaxTxSearches {
		for range 2 {
			go func() { errs <- search(fmt.Sprint("tx.height=", i)) }()
		}
	}
	require.Eventually(t, func() bool { return node.searches.Load() == tx.MaxTxSearches }, time.Second, time.Millisecond)
	require.Equal(t, codes.ResourceExhausted, status.Code(search("tx.height>0")))

	close(node.release)
	for range 2 * tx.MaxTxSearches {
		require.NoError(t, <-errs)
	}
	require.NoError(t, search("tx.height>0"))
}
