// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build tools

// Blank-importing this package from an application's otel.instrumentation.go
// enables all of dd-trace-go's otelc instrumentation, the way
// github.com/DataDog/dd-trace-go/orchestrion/all/v2 does for orchestrion.
//
// Each import contributes the rule files sitting next to that package.
//
// Two packages are opt-in and must not be imported here: crashtracker and
// instrumentation/errortrace. An application imports them itself.
package all

import (
	// Core tracer (build-mode flag, tracer lifecycle, goroutine-local storage).
	_ "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"

	// OpenTelemetry API bridge.
	_ "github.com/DataDog/dd-trace-go/v2/ddtrace/opentelemetry"

	// AppSec operation GLS lifecycle.
	_ "github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/dyngo"

	// CI Visibility for go test (testing and testify/suite).
	_ "github.com/DataDog/dd-trace-go/v2/civisibility"

	// Profiler lifecycle.
	_ "github.com/DataDog/dd-trace-go/v2/profiler"

	// Integrations.
	_ "github.com/DataDog/dd-trace-go/contrib/99designs/gqlgen/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/IBM/sarama/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/Shopify/sarama/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/aerospike/aerospike-client-go.v7/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/aws/aws-sdk-go-v2/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/aws/aws-sdk-go/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/aws/datadog-lambda-go/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/cloud.google.com/go/pubsub.v1/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/cloud.google.com/go/pubsub.v2/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/cloudevents/sdk-go.v2/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/confluentinc/confluent-kafka-go/kafka.v2/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/confluentinc/confluent-kafka-go/kafka/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/connectrpc.com/connect.v2/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/connectrpc.com/connect/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/database/sql/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/elastic/go-elasticsearch.v6/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/gin-gonic/gin/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/go-chi/chi.v5/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/go-chi/chi/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/go-redis/redis.v7/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/go-redis/redis.v8/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/go-redis/redis/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/go.mongodb.org/mongo-driver.v2/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/go.mongodb.org/mongo-driver/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/go.uber.org/zap/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/gocql/gocql/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/gofiber/fiber.v2/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/gomodule/redigo/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/google.golang.org/grpc/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/gorilla/mux/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/gorm.io/gorm.v1/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/graph-gophers/graphql-go/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/graphql-go/graphql/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/hashicorp/vault/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/jackc/pgx.v5/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/julienschmidt/httprouter/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/k8s.io/client-go/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/labstack/echo.v4/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/labstack/echo.v5/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/log/slog/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/net/http/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/opensearch-project/opensearch-go.v4/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/os/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/redis/go-redis.v9/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/redis/rueidis/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/rs/zerolog/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/segmentio/kafka-go/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/sirupsen/logrus/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/twitchtv/twirp/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/twmb/franz-go/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/valkey-io/valkey-go/otelc/v2"
	_ "github.com/DataDog/dd-trace-go/contrib/valyala/fasthttp/otelc/v2"
)
