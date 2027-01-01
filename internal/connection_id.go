package wsgw

import (
	"context"
	"wsgw/internal/contract"

	"github.com/rs/xid"
)

func CreateID(_ context.Context) contract.ConnectionID {
	return contract.ConnectionID(xid.New().String())
}
