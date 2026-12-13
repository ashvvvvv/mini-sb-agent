//go:build minimal && !with_vless && !with_utls

package tls

import (
	"context"
	"errors"

	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
)

func NewRealityServer(context.Context, log.Logger, option.InboundTLSOptions) (ServerConfig, error) {
	return nil, errors.New("Reality server requires with_vless or with_utls")
}
