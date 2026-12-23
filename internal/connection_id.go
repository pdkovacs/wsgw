package wsgw

import (
	"context"
	"wsgw/internal/contract"

	"github.com/rs/xid"
	"github.com/rs/zerolog"
)

func CreateID(ctx context.Context) contract.ConnectionID {
	logger := zerolog.Ctx(ctx)
	connectionId := xid.New().String()
	logger.Debug().Str(contract.ConnectionIDKey, connectionId).Msg("connectionId created")
	return contract.ConnectionID(connectionId)
}
