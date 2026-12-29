//go:build wireinject
// +build wireinject

// The build tag makes sure the stub is not built in the final build.

package main

import (
	"github.com/go-kratos/kratos/v3"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/client"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/data"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/server"
	"github.com/go-pantheon/janus/app/gate/internal/service/push"
	"github.com/google/wire"
	"log/slog"
)

func initApp(*conf.Server, *conf.Label, *conf.Registry, *conf.Data, *slog.Logger, *health.Server, *admission.Gate, *server.Deployment) (*kratos.App, func(), error) {
	panic(wire.Build(server.ProviderSet, data.ProviderSet, service.ProviderSet, push.ProviderSet, client.ProviderSet, newApp))
}
