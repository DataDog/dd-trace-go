module github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration

go 1.26.0

require (
	cloud.google.com/go/pubsub v1.50.1
	cloud.google.com/go/pubsub/v2 v2.0.0
	connectrpc.com/connect v1.21.1
	connectrpc.com/connect/v2 v2.2.0
	connectrpc.com/grpchealth/v2 v2.1.0
	connectrpc.com/grpcreflect/v2 v2.0.0
	example.com/aerospikedep v0.0.0-00010101000000-000000000000
	example.com/awsv1dep v0.0.0-00010101000000-000000000000
	example.com/awsv2dep v0.0.0-00010101000000-000000000000
	example.com/chidep v0.0.0-00010101000000-000000000000
	example.com/clickhousedep v0.0.0-00010101000000-000000000000
	example.com/cloudeventsdep v0.0.0-00010101000000-000000000000
	example.com/confluentkafkadep v0.0.0-00010101000000-000000000000
	example.com/connectdep v0.0.0-00010101000000-000000000000
	example.com/connectv2dep v0.0.0-00010101000000-000000000000
	example.com/ddspandep v0.0.0-00010101000000-000000000000
	example.com/echodep v0.0.0-00010101000000-000000000000
	example.com/elasticsearchdep v0.0.0-00010101000000-000000000000
	example.com/fasthttpdep v0.0.0-00010101000000-000000000000
	example.com/fiberdep v0.0.0-00010101000000-000000000000
	example.com/franzgodep v0.0.0-00010101000000-000000000000
	example.com/gindep v0.0.0-00010101000000-000000000000
	example.com/gocqldep v0.0.0-00010101000000-000000000000
	example.com/goredisdep v0.0.0-00010101000000-000000000000
	example.com/gorillamuxdep v0.0.0-00010101000000-000000000000
	example.com/gormdep v0.0.0-00010101000000-000000000000
	example.com/gqlgendep v0.0.0-00010101000000-000000000000
	example.com/graphgophersdep v0.0.0-00010101000000-000000000000
	example.com/graphqlgodep v0.0.0-00010101000000-000000000000
	example.com/grpcdep v0.0.0-00010101000000-000000000000
	example.com/httpdep v0.0.0-00010101000000-000000000000
	example.com/httprouterdep v0.0.0-00010101000000-000000000000
	example.com/k8sclientgodep v0.0.0-00010101000000-000000000000
	example.com/mongodep v0.0.0-00010101000000-000000000000
	example.com/opensearchdep v0.0.0-00010101000000-000000000000
	example.com/pgxdep v0.0.0-00010101000000-000000000000
	example.com/pubsubdep v0.0.0-00010101000000-000000000000
	example.com/rueidisdep v0.0.0-00010101000000-000000000000
	example.com/saramadep v0.0.0-00010101000000-000000000000
	example.com/twirpdep v0.0.0-00010101000000-000000000000
	example.com/valkeydep v0.0.0-00010101000000-000000000000
	example.com/vaultdep v0.0.0-00010101000000-000000000000
	example.com/zapdep v0.0.0-00010101000000-000000000000
	example.com/zerologdep v0.0.0-00010101000000-000000000000
	github.com/99designs/gqlgen v0.17.97
	github.com/ClickHouse/clickhouse-go/v2 v2.48.0
	github.com/DataDog/dd-trace-go/contrib/ClickHouse/clickhouse-go.v2/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/IBM/sarama/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/Shopify/sarama/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/aerospike/aerospike-client-go.v7/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/aws/aws-sdk-go-v2/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/aws/aws-sdk-go/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/aws/datadog-lambda-go/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/cloud.google.com/go/pubsub.v1/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/cloud.google.com/go/pubsub.v2/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/cloudevents/sdk-go.v2/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/confluentinc/confluent-kafka-go/kafka.v2/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/confluentinc/confluent-kafka-go/kafka/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/connectrpc.com/connect/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/elastic/go-elasticsearch.v6/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/gin-gonic/gin/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/go-redis/redis.v7/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/go-redis/redis.v8/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/go-redis/redis/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/go.mongodb.org/mongo-driver.v2/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/go.mongodb.org/mongo-driver/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/gocql/gocql/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/gorilla/mux/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/gorm.io/gorm.v1/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/graph-gophers/graphql-go/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/graphql-go/graphql/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/hashicorp/vault/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/jackc/pgx.v5/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/julienschmidt/httprouter/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/k8s.io/client-go/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/log/slog/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/net/http/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/opensearch-project/opensearch-go.v4/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/redis/go-redis.v9/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/redis/rueidis/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/rs/zerolog/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/segmentio/kafka-go/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/sirupsen/logrus/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/twitchtv/twirp/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/twmb/franz-go/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/valkey-io/valkey-go/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/valyala/fasthttp/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/instrumentation/testutils/containers/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/orchestrion/all/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/otelc/all/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/v2 v2.14.0-dev
	github.com/DataDog/go-libddwaf/v5 v5.1.0
	github.com/DataDog/orchestrion v1.15.0
	github.com/IBM/sarama v1.44.0
	github.com/Shopify/sarama v1.38.1
	github.com/aerospike/aerospike-client-go/v7 v7.10.2
	github.com/aws/aws-lambda-go v1.46.0
	github.com/aws/aws-sdk-go v1.55.6
	github.com/aws/aws-sdk-go-v2 v1.43.2
	github.com/aws/aws-sdk-go-v2/config v1.32.33
	github.com/aws/aws-sdk-go-v2/credentials v1.19.32
	github.com/aws/aws-sdk-go-v2/service/dynamodb v1.44.0
	github.com/aws/smithy-go v1.27.5
	github.com/cenkalti/backoff/v4 v4.3.0
	github.com/cloudevents/sdk-go/v2 v2.16.2
	github.com/confluentinc/confluent-kafka-go v1.9.2
	github.com/confluentinc/confluent-kafka-go/v2 v2.15.0
	github.com/elastic/go-elasticsearch/v6 v6.8.5
	github.com/elastic/go-elasticsearch/v7 v7.17.1
	github.com/elastic/go-elasticsearch/v8 v8.12.1
	github.com/gin-gonic/gin v1.10.1
	github.com/go-chi/chi v1.5.5
	github.com/go-chi/chi/v5 v5.5.0
	github.com/go-redis/redis v6.15.9+incompatible
	github.com/go-redis/redis/v7 v7.4.1
	github.com/go-redis/redis/v8 v8.11.5
	github.com/gocql/gocql v1.7.0
	github.com/gofiber/fiber/v2 v2.52.14
	github.com/gomodule/redigo v1.9.2
	github.com/google/uuid v1.6.0
	github.com/gorilla/mux v1.8.1
	github.com/graph-gophers/graphql-go v1.5.0
	github.com/graphql-go/graphql v0.8.1
	github.com/graphql-go/handler v0.2.4
	github.com/hashicorp/vault/api v1.23.0
	github.com/jackc/pgx/v5 v5.9.2
	github.com/julienschmidt/httprouter v1.3.0
	github.com/labstack/echo/v4 v4.16.3
	github.com/labstack/echo/v5 v5.4.1
	github.com/mattn/go-sqlite3 v1.14.22
	github.com/opensearch-project/opensearch-go/v4 v4.7.3
	github.com/redis/go-redis/v9 v9.7.3
	github.com/redis/rueidis v1.0.80
	github.com/redis/rueidis/rueidisaside v1.0.80
	github.com/redis/rueidis/rueidisotel v1.0.80
	github.com/rs/zerolog v1.35.1
	github.com/segmentio/kafka-go v0.4.42
	github.com/sirupsen/logrus v1.10.2
	github.com/stretchr/testify v1.12.1
	github.com/testcontainers/testcontainers-go v0.44.0
	github.com/testcontainers/testcontainers-go/modules/cassandra v0.44.0
	github.com/testcontainers/testcontainers-go/modules/elasticsearch v0.44.0
	github.com/testcontainers/testcontainers-go/modules/gcloud v0.44.0
	github.com/testcontainers/testcontainers-go/modules/kafka v0.44.0
	github.com/testcontainers/testcontainers-go/modules/postgres v0.44.0
	github.com/testcontainers/testcontainers-go/modules/redis v0.44.0
	github.com/testcontainers/testcontainers-go/modules/vault v0.44.0
	github.com/tinylib/msgp v1.6.5
	github.com/twitchtv/twirp v8.1.3+incompatible
	github.com/twmb/franz-go v1.22.0
	github.com/valkey-io/valkey-go v1.0.74
	github.com/valyala/fasthttp v1.75.0
	github.com/vektah/gqlparser/v2 v2.5.63
	github.com/xlab/treeprint v1.2.0
	go.mongodb.org/mongo-driver v1.17.7
	go.mongodb.org/mongo-driver/v2 v2.5.0
	go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp v0.71.0
	go.opentelemetry.io/otel v1.47.0
	go.opentelemetry.io/otel/metric v1.47.0
	go.opentelemetry.io/otel/trace v1.47.0
	go.uber.org/zap v1.28.0
	golang.org/x/sys v0.50.0
	google.golang.org/api v0.278.0
	google.golang.org/grpc v1.84.0
	google.golang.org/grpc/examples v0.0.0-20250407062114-b368379ef8f6
	google.golang.org/protobuf v1.36.12
	gorm.io/driver/sqlite v1.5.7
	gorm.io/gorm v1.25.12
	gotest.tools/v3 v3.5.2
	k8s.io/apimachinery v0.37.1
	k8s.io/client-go v0.35.1
)

require (
	github.com/ClickHouse/ch-go v0.74.0 // indirect
	github.com/DataDog/dd-trace-go/contrib/ClickHouse/clickhouse-go.v2/otelc/v2 v2.0.0-00010101000000-000000000000 // indirect
	github.com/andybalholm/brotli v1.2.2 // indirect
	github.com/go-faster/city v1.0.1 // indirect
	github.com/go-faster/errors v0.7.1 // indirect
	github.com/go-openapi/swag/cmdutils v0.27.1 // indirect
	github.com/go-openapi/swag/conv v0.27.1 // indirect
	github.com/go-openapi/swag/fileutils v0.27.1 // indirect
	github.com/go-openapi/swag/jsonutils v0.27.1 // indirect
	github.com/go-openapi/swag/loading v0.27.1 // indirect
	github.com/go-openapi/swag/mangling v0.27.1 // indirect
	github.com/go-openapi/swag/netutils v0.27.1 // indirect
	github.com/go-openapi/swag/pools v0.27.1 // indirect
	github.com/go-openapi/swag/stringutils v0.27.1 // indirect
	github.com/go-openapi/swag/typeutils v0.27.1 // indirect
	github.com/go-openapi/swag/yamlutils v0.27.1 // indirect
	github.com/paulmach/orb v0.13.0 // indirect
	github.com/segmentio/asm v1.2.1 // indirect
	github.com/shopspring/decimal v1.4.0 // indirect
	github.com/testcontainers/testcontainers-go/modules/clickhouse v0.42.0 // indirect
)

require (
	cloud.google.com/go v0.123.0 // indirect
	cloud.google.com/go/auth v0.20.0 // indirect
	cloud.google.com/go/auth/oauth2adapt v0.2.8 // indirect
	cloud.google.com/go/compute/metadata v0.9.0 // indirect
	cloud.google.com/go/iam v1.5.3 // indirect
	dario.cat/mergo v1.0.2 // indirect
	github.com/Azure/go-ansiterm v0.0.0-20250102033503-faa5f7b0171c // indirect
	github.com/DataDog/datadog-agent/comp/core/tagger/origindetection v0.86.2 // indirect
	github.com/DataDog/datadog-agent/pkg/obfuscate v0.86.2 // indirect
	github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/otlp/attributes v0.86.2 // indirect
	github.com/DataDog/datadog-agent/pkg/proto v0.86.2 // indirect
	github.com/DataDog/datadog-agent/pkg/remoteconfig/state v0.86.2 // indirect
	github.com/DataDog/datadog-agent/pkg/trace v0.86.2 // indirect
	github.com/DataDog/datadog-agent/pkg/trace/log v0.86.2 // indirect
	github.com/DataDog/datadog-agent/pkg/trace/stats v0.86.2 // indirect
	github.com/DataDog/datadog-agent/pkg/trace/traceutil v0.86.2 // indirect
	github.com/DataDog/datadog-go/v5 v5.9.1 // indirect
	github.com/DataDog/dd-trace-go/contrib/99designs/gqlgen/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/99designs/gqlgen/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/IBM/sarama/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/Shopify/sarama/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/aerospike/aerospike-client-go.v7/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/aws/aws-sdk-go-v2/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/aws/aws-sdk-go/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/aws/datadog-lambda-go/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/cloud.google.com/go/pubsub.v1/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/cloud.google.com/go/pubsub.v2/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/cloudevents/sdk-go.v2/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/confluentinc/confluent-kafka-go/kafka.v2/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/confluentinc/confluent-kafka-go/kafka/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/connectrpc.com/connect.v2/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/connectrpc.com/connect.v2/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/connectrpc.com/connect/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/database/sql/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/database/sql/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/elastic/go-elasticsearch.v6/otelc/v2 v2.13.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/gin-gonic/gin/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/go-chi/chi.v5/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/go-chi/chi.v5/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/go-chi/chi/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/go-chi/chi/v2 v2.14.0-dev
	github.com/DataDog/dd-trace-go/contrib/go-redis/redis.v7/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/go-redis/redis.v8/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/go-redis/redis/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/go.mongodb.org/mongo-driver.v2/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/go.mongodb.org/mongo-driver/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/go.uber.org/zap/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/go.uber.org/zap/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/gocql/gocql/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/gofiber/fiber.v2/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/gofiber/fiber.v2/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/gomodule/redigo/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/gomodule/redigo/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/google.golang.org/grpc/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/google.golang.org/grpc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/gorilla/mux/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/gorm.io/gorm.v1/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/graph-gophers/graphql-go/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/graphql-go/graphql/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/hashicorp/vault/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/jackc/pgx.v5/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/julienschmidt/httprouter/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/k8s.io/client-go/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/labstack/echo.v4/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/labstack/echo.v4/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/labstack/echo.v5/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/labstack/echo.v5/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/net/http/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/opensearch-project/opensearch-go.v4/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/os/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/redis/go-redis.v9/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/redis/rueidis/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/rs/zerolog/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/segmentio/kafka-go/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/twitchtv/twirp/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/twmb/franz-go/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/valkey-io/valkey-go/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/dd-trace-go/contrib/valyala/fasthttp/otelc/v2 v2.14.0-dev // indirect
	github.com/DataDog/go-runtime-metrics-internal v0.0.4-0.20260217080614-b0f4edc38a6d // indirect
	github.com/DataDog/go-sqllexer v0.2.6 // indirect
	github.com/DataDog/go-tuf v1.1.1-0.5.2 // indirect
	github.com/DataDog/gostackparse v0.7.1-0.20261217092131-635f637d1f69 // indirect
	github.com/DataDog/sketches-go v1.4.8 // indirect
	github.com/Microsoft/go-winio v0.6.4 // indirect
	github.com/agnivade/levenshtein v1.2.1 // indirect
	github.com/antithesishq/antithesis-sdk-go v0.8.0 // indirect
	github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream v1.7.15 // indirect
	github.com/aws/aws-sdk-go-v2/feature/ec2/imds v1.18.33 // indirect
	github.com/aws/aws-sdk-go-v2/internal/configsources v1.4.33 // indirect
	github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 v2.7.33 // indirect
	github.com/aws/aws-sdk-go-v2/internal/v4a v1.4.34 // indirect
	github.com/aws/aws-sdk-go-v2/service/eventbridge v1.40.0 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding v1.13.14 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/checksum v1.9.26 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/endpoint-discovery v1.10.17 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/presigned-url v1.13.33 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/s3shared v1.19.34 // indirect
	github.com/aws/aws-sdk-go-v2/service/kinesis v1.43.5 // indirect
	github.com/aws/aws-sdk-go-v2/service/kms v1.30.1 // indirect
	github.com/aws/aws-sdk-go-v2/service/lambda v1.101.0 // indirect
	github.com/aws/aws-sdk-go-v2/service/s3 v1.106.2 // indirect
	github.com/aws/aws-sdk-go-v2/service/sfn v1.35.7 // indirect
	github.com/aws/aws-sdk-go-v2/service/signin v1.5.2 // indirect
	github.com/aws/aws-sdk-go-v2/service/sns v1.34.7 // indirect
	github.com/aws/aws-sdk-go-v2/service/sqs v1.38.8 // indirect
	github.com/aws/aws-sdk-go-v2/service/sso v1.33.2 // indirect
	github.com/aws/aws-sdk-go-v2/service/ssooidc v1.38.2 // indirect
	github.com/aws/aws-sdk-go-v2/service/sts v1.45.2 // indirect
	github.com/aws/aws-xray-sdk-go/v2 v2.0.0 // indirect
	github.com/aymanbagabas/go-osc52/v2 v2.0.1 // indirect
	github.com/blakesmith/ar v0.0.0-20190502131153-809d4375e1fb // indirect
	github.com/bytedance/sonic v1.12.6 // indirect
	github.com/bytedance/sonic/loader v0.2.1 // indirect
	github.com/cenkalti/backoff/v5 v5.0.3 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/charmbracelet/colorprofile v0.4.3 // indirect
	github.com/charmbracelet/lipgloss v1.1.0 // indirect
	github.com/charmbracelet/x/ansi v0.11.8 // indirect
	github.com/charmbracelet/x/cellbuf v0.0.15 // indirect
	github.com/charmbracelet/x/term v0.2.2 // indirect
	github.com/clipperhouse/displaywidth v0.11.0 // indirect
	github.com/clipperhouse/uax29/v2 v2.7.0 // indirect
	github.com/cloudwego/base64x v0.1.4 // indirect
	github.com/cloudwego/iasm v0.2.0 // indirect
	github.com/coder/websocket v1.8.15 // indirect
	github.com/containerd/errdefs v1.0.0 // indirect
	github.com/containerd/errdefs/pkg v0.3.0 // indirect
	github.com/containerd/log v0.1.0 // indirect
	github.com/containerd/platforms v0.2.1 // indirect
	github.com/cpuguy83/dockercfg v0.3.2 // indirect
	github.com/cpuguy83/go-md2man/v2 v2.0.7 // indirect
	github.com/dave/dst v0.27.4 // indirect
	github.com/davecgh/go-spew v1.1.2-0.20180830191138-d8f796af33cc // indirect
	github.com/dgryski/go-rendezvous v0.0.0-20200823014737-9f7001d12a5f // indirect
	github.com/distribution/reference v0.6.0 // indirect
	github.com/docker/go-connections v0.7.0 // indirect
	github.com/docker/go-units v0.5.0 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/eapache/go-resiliency v1.7.0 // indirect
	github.com/eapache/go-xerial-snappy v0.0.0-20230731223053-c322873962e3 // indirect
	github.com/eapache/queue v1.1.0 // indirect
	github.com/ebitengine/purego v0.11.1 // indirect
	github.com/elastic/elastic-transport-go/v8 v8.4.0 // indirect
	github.com/emicklei/go-restful/v3 v3.13.0 // indirect
	github.com/felixge/httpsnoop v1.1.0 // indirect
	github.com/fsnotify/fsnotify v1.10.1 // indirect
	github.com/fxamacker/cbor/v2 v2.9.1 // indirect
	github.com/gabriel-vasile/mimetype v1.4.8 // indirect
	github.com/gin-contrib/sse v1.0.0 // indirect
	github.com/go-jose/go-jose/v4 v4.1.6 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/go-ole/go-ole v1.3.0 // indirect
	github.com/go-openapi/jsonpointer v1.0.0 // indirect
	github.com/go-openapi/jsonreference v1.0.0 // indirect
	github.com/go-openapi/swag v0.27.1 // indirect
	github.com/go-playground/locales v0.14.1 // indirect
	github.com/go-playground/universal-translator v0.18.1 // indirect
	github.com/go-playground/validator/v10 v10.23.0 // indirect
	github.com/go-viper/mapstructure/v2 v2.5.0 // indirect
	github.com/goccy/go-json v0.10.4 // indirect
	github.com/goccy/go-yaml v1.19.2 // indirect
	github.com/golang/snappy v1.0.0 // indirect
	github.com/google/gnostic-models v0.7.0 // indirect
	github.com/google/go-cmp v0.7.0 // indirect
	github.com/google/go-tpm v0.9.8 // indirect
	github.com/google/pprof v0.0.0-20250403155104-27863c87afa6 // indirect
	github.com/google/s2a-go v0.1.9 // indirect
	github.com/googleapis/enterprise-certificate-proxy v0.3.15 // indirect
	github.com/googleapis/gax-go/v2 v2.22.0 // indirect
	github.com/hailocab/go-hostpool v0.0.0-20160125115350-e80d13ce29ed // indirect
	github.com/hashicorp/errwrap v1.1.0 // indirect
	github.com/hashicorp/go-cleanhttp v0.5.2 // indirect
	github.com/hashicorp/go-multierror v1.1.1 // indirect
	github.com/hashicorp/go-retryablehttp v0.7.8 // indirect
	github.com/hashicorp/go-rootcerts v1.0.2 // indirect
	github.com/hashicorp/go-secure-stdlib/parseutil v0.2.0 // indirect
	github.com/hashicorp/go-secure-stdlib/strutil v0.1.2 // indirect
	github.com/hashicorp/go-sockaddr v1.0.7 // indirect
	github.com/hashicorp/go-uuid v1.0.3 // indirect
	github.com/hashicorp/go-version v1.9.0 // indirect
	github.com/hashicorp/golang-lru/v2 v2.0.7 // indirect
	github.com/hashicorp/hcl v1.0.1-vault-7 // indirect
	github.com/hashicorp/vault/sdk v0.15.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	github.com/jcmturner/aescts/v2 v2.0.0 // indirect
	github.com/jcmturner/dnsutils/v2 v2.0.0 // indirect
	github.com/jcmturner/gofork v1.7.6 // indirect
	github.com/jcmturner/gokrb5/v8 v8.4.4 // indirect
	github.com/jcmturner/rpc/v2 v2.0.3 // indirect
	github.com/jinzhu/inflection v1.0.0 // indirect
	github.com/jinzhu/now v1.1.5 // indirect
	github.com/jmespath/go-jmespath v0.4.0 // indirect
	github.com/json-iterator/go v1.1.12 // indirect
	github.com/klauspost/compress v1.20.3 // indirect
	github.com/klauspost/cpuid/v2 v2.4.0 // indirect
	github.com/labstack/gommon v0.5.0 // indirect
	github.com/leodido/go-urn v1.4.0 // indirect
	github.com/linkdata/deadlock v0.5.5 // indirect
	github.com/lucasb-eyer/go-colorful v1.4.1 // indirect
	github.com/lufia/plan9stats v0.0.0-20260802145828-341c2f0c90b5 // indirect
	github.com/magiconair/properties v1.8.10 // indirect
	github.com/mattn/go-colorable v0.1.16 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/mattn/go-runewidth v0.0.28 // indirect
	github.com/mdelapenya/tlscert v0.2.0 // indirect
	github.com/minio/highwayhash v1.0.4 // indirect
	github.com/minio/simdjson-go v0.4.5 // indirect
	github.com/mitchellh/go-homedir v1.1.0 // indirect
	github.com/mitchellh/mapstructure v1.5.1-0.20231216201459-8508981c8b6c // indirect
	github.com/moby/docker-image-spec v1.3.1 // indirect
	github.com/moby/go-archive v0.3.0 // indirect
	github.com/moby/moby/api v1.55.0 // indirect
	github.com/moby/moby/client v0.5.1 // indirect
	github.com/moby/patternmatcher v0.6.1 // indirect
	github.com/moby/sys/sequential v0.7.0 // indirect
	github.com/moby/sys/user v0.4.1 // indirect
	github.com/moby/sys/userns v0.1.0 // indirect
	github.com/moby/term v0.5.2 // indirect
	github.com/modern-go/concurrent v0.0.0-20180306012644-bacd9c7ef1dd // indirect
	github.com/modern-go/reflect2 v1.0.3-0.20250322232337-35a7c28c31ee // indirect
	github.com/molecule-man/go-brrr v1.1.1 // indirect
	github.com/montanaflynn/stats v0.7.1 // indirect
	github.com/muesli/termenv v0.16.0 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/nats-io/jwt/v2 v2.8.2 // indirect
	github.com/nats-io/nats-server/v2 v2.14.5 // indirect
	github.com/nats-io/nats.go v1.53.1 // indirect
	github.com/nats-io/nkeys v0.4.16 // indirect
	github.com/nats-io/nuid v1.0.1 // indirect
	github.com/opencontainers/go-digest v1.0.0 // indirect
	github.com/opencontainers/image-spec v1.1.1 // indirect
	github.com/outcaste-io/ristretto v0.2.3 // indirect
	github.com/pelletier/go-toml/v2 v2.2.3 // indirect
	github.com/petermattis/goid v0.0.0-20260820044319-269ab09b5261 // indirect
	github.com/philhofer/fwd v1.2.0 // indirect
	github.com/pierrec/lz4/v4 v4.1.30 // indirect
	github.com/pkg/errors v0.9.1 // indirect
	github.com/planetscale/vtprotobuf v0.6.1-0.20240319094008-0393e58bdf10 // indirect
	github.com/polyfloyd/go-errorlint v1.8.1-0.20250906200200-9b25878c4dea // indirect
	github.com/power-devops/perfstat v0.0.0-20260805114148-88456608a4f6 // indirect
	github.com/puzpuzpuz/xsync/v4 v4.5.0 // indirect
	github.com/rcrowley/go-metrics v0.0.0-20201227073835-cf1acfcdf475 // indirect
	github.com/richardartoul/molecule v1.0.1-0.20240531184615-7ca0df43c0b3 // indirect
	github.com/rivo/uniseg v0.4.7 // indirect
	github.com/russross/blackfriday/v2 v2.1.0 // indirect
	github.com/ryanuber/go-glob v1.0.0 // indirect
	github.com/secure-systems-lab/go-securesystemslib v0.11.1 // indirect
	github.com/shirou/gopsutil/v4 v4.26.9 // indirect
	github.com/sony/gobreaker v0.5.0 // indirect
	github.com/sosodev/duration v1.4.0 // indirect
	github.com/spaolacci/murmur3 v1.1.0 // indirect
	github.com/spf13/pflag v1.0.10 // indirect
	github.com/stretchr/objx v0.5.3 // indirect
	github.com/testcontainers/testcontainers-go/modules/mongodb v0.44.0 // indirect
	github.com/testcontainers/testcontainers-go/modules/opensearch v0.44.0 // indirect
	github.com/testcontainers/testcontainers-go/modules/valkey v0.44.0 // indirect
	github.com/tklauser/go-sysconf v0.4.0 // indirect
	github.com/tklauser/numcpus v0.12.0 // indirect
	github.com/trailofbits/go-mutexasserts v0.0.0-20250514102930-c1f3d2e37561 // indirect
	github.com/twitchyliquid64/golang-asm v0.15.1 // indirect
	github.com/twmb/franz-go/pkg/kmsg v1.14.0 // indirect
	github.com/ugorji/go/codec v1.2.12 // indirect
	github.com/urfave/cli/v2 v2.27.7 // indirect
	github.com/valyala/bytebufferpool v1.0.0 // indirect
	github.com/valyala/fasttemplate v1.2.2 // indirect
	github.com/x448/float16 v0.8.4 // indirect
	github.com/xdg-go/pbkdf2 v1.0.0 // indirect
	github.com/xdg-go/scram v1.2.0 // indirect
	github.com/xdg-go/stringprep v1.0.4 // indirect
	github.com/xeipuuv/gojsonpointer v0.0.0-20190905194746-02993c407bfb // indirect
	github.com/xeipuuv/gojsonreference v0.0.0-20180127040603-bd5ef7bd5415 // indirect
	github.com/xeipuuv/gojsonschema v1.2.0 // indirect
	github.com/xo/terminfo v1.0.0 // indirect
	github.com/xrash/smetrics v0.0.0-20250705151800-55b8f293f342 // indirect
	github.com/youmark/pkcs8 v0.0.0-20240726163527-a2c0da244d78 // indirect
	github.com/yuin/gopher-lua v1.1.1 // indirect
	github.com/yusufpapurcu/wmi v1.2.4 // indirect
	go.einride.tech/aip v0.73.0 // indirect
	go.opencensus.io v0.24.0 // indirect
	go.opentelemetry.io/auto/sdk v1.2.1 // indirect
	go.opentelemetry.io/collector/component v1.69.0 // indirect
	go.opentelemetry.io/collector/featuregate v1.69.0 // indirect
	go.opentelemetry.io/collector/pdata v1.69.0 // indirect
	go.opentelemetry.io/collector/pdata/pprofile v0.163.0 // indirect
	go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc v0.67.0 // indirect
	go.opentelemetry.io/otel/log v1.47.0 // indirect
	go.opentelemetry.io/otel/sdk v1.47.0 // indirect
	go.opentelemetry.io/otelc/pkg v0.1.0 // indirect
	go.opentelemetry.io/proto/otlp v1.11.1 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	go.uber.org/mock v0.6.0 // indirect
	go.uber.org/multierr v1.11.0 // indirect
	go.yaml.in/yaml/v2 v2.4.4 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/arch v0.8.0 // indirect
	golang.org/x/crypto v0.60.0 // indirect
	golang.org/x/exp v0.0.0-20261011100332-faecfb24eb49 // indirect
	golang.org/x/mod v0.42.0 // indirect
	golang.org/x/net v0.64.0 // indirect
	golang.org/x/oauth2 v0.36.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/term v0.48.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	golang.org/x/time v0.16.0 // indirect
	golang.org/x/tools v0.52.0 // indirect
	golang.org/x/xerrors v0.0.0-20240903120638-7835f813f4da // indirect
	google.golang.org/genproto v0.0.0-20260319201613-d00831a3d3e7 // indirect
	google.golang.org/genproto/googleapis/api v0.0.0-20260928230214-8a89bd6388cc // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261019180522-ce908d29299b // indirect
	gopkg.in/evanphx/json-patch.v4 v4.13.0 // indirect
	gopkg.in/inf.v0 v0.9.1 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
	k8s.io/api v0.35.1 // indirect
	k8s.io/klog/v2 v2.140.0 // indirect
	k8s.io/kube-openapi v0.0.0-20260721132016-d427ff9ee9ad // indirect
	k8s.io/utils v0.0.0-20260626114624-be93311217bd // indirect
	sigs.k8s.io/json v0.0.0-20250730193827-2d320260d730 // indirect
	sigs.k8s.io/randfill v1.0.0 // indirect
	sigs.k8s.io/structured-merge-diff/v6 v6.4.2 // indirect
	sigs.k8s.io/yaml v1.6.0 // indirect
	software.sslmate.com/src/go-pkcs12 v0.7.3 // indirect
)

require (
	example.com/slogdep v0.0.0-00010101000000-000000000000
	github.com/DataDog/dd-trace-go/contrib/log/slog/otelc/v2 v2.14.0-dev // indirect
)

require (
	example.com/logrusdep v0.0.0-00010101000000-000000000000
	github.com/DataDog/dd-trace-go/contrib/sirupsen/logrus/otelc/v2 v2.14.0-dev // indirect
)

replace (
	example.com/aerospikedep => ./internal/aerospikedep
	example.com/awsv1dep => ./internal/awsv1dep
	example.com/awsv2dep => ./internal/awsv2dep
	example.com/chidep => ./internal/chidep
	example.com/clickhousedep => ./internal/clickhousedep
	example.com/cloudeventsdep => ./internal/cloudeventsdep
	example.com/confluentkafkadep => ./internal/confluentkafkadep
	example.com/connectdep => ./internal/connectdep
	example.com/connectv2dep => ./internal/connectv2dep
	example.com/ddspandep => ./internal/ddspandep
	example.com/echodep => ./internal/echodep
	example.com/elasticsearchdep => ./internal/elasticsearchdep
	example.com/fasthttpdep => ./internal/fasthttpdep
	example.com/fiberdep => ./internal/fiberdep
	example.com/franzgodep => ./internal/franzgodep
	example.com/gindep => ./internal/gindep
	example.com/gocqldep => ./internal/gocqldep
	example.com/goredisdep => ./internal/goredisdep
	example.com/gorillamuxdep => ./internal/gorillamuxdep
	example.com/gormdep => ./internal/gormdep
	example.com/gqlgendep => ./internal/gqlgendep
	example.com/graphgophersdep => ./internal/graphgophersdep
	example.com/graphqlgodep => ./internal/graphqlgodep
	example.com/grpcdep => ./internal/grpcdep
	example.com/httpdep => ./internal/httpdep
	example.com/httprouterdep => ./internal/httprouterdep
	example.com/k8sclientgodep => ./internal/k8sclientgodep
	example.com/logrusdep => ./internal/logrusdep
	example.com/mongodep => ./internal/mongodep
	example.com/opensearchdep => ./internal/opensearchdep
	example.com/pgxdep => ./internal/pgxdep
	example.com/pubsubdep => ./internal/pubsubdep
	example.com/rueidisdep => ./internal/rueidisdep
	example.com/saramadep => ./internal/saramadep
	example.com/slogdep => ./internal/slogdep
	example.com/twirpdep => ./internal/twirpdep
	example.com/valkeydep => ./internal/valkeydep
	example.com/vaultdep => ./internal/vaultdep
	example.com/zapdep => ./internal/zapdep
	example.com/zerologdep => ./internal/zerologdep
	github.com/DataDog/dd-trace-go/contrib/99designs/gqlgen/otelc/v2 => ../../../contrib/99designs/gqlgen/otelc
	github.com/DataDog/dd-trace-go/contrib/99designs/gqlgen/v2 => ../../../contrib/99designs/gqlgen
	github.com/DataDog/dd-trace-go/contrib/ClickHouse/clickhouse-go.v2/otelc/v2 => ../../../contrib/ClickHouse/clickhouse-go.v2/otelc
	github.com/DataDog/dd-trace-go/contrib/ClickHouse/clickhouse-go.v2/v2 => ../../../contrib/ClickHouse/clickhouse-go.v2
	github.com/DataDog/dd-trace-go/contrib/IBM/sarama/otelc/v2 => ../../../contrib/IBM/sarama/otelc
	github.com/DataDog/dd-trace-go/contrib/IBM/sarama/v2 => ../../../contrib/IBM/sarama
	github.com/DataDog/dd-trace-go/contrib/Shopify/sarama/otelc/v2 => ../../../contrib/Shopify/sarama/otelc
	github.com/DataDog/dd-trace-go/contrib/Shopify/sarama/v2 => ../../../contrib/Shopify/sarama
	github.com/DataDog/dd-trace-go/contrib/aerospike/aerospike-client-go.v7/otelc/v2 => ../../../contrib/aerospike/aerospike-client-go.v7/otelc
	github.com/DataDog/dd-trace-go/contrib/aerospike/aerospike-client-go.v7/v2 => ../../../contrib/aerospike/aerospike-client-go.v7
	github.com/DataDog/dd-trace-go/contrib/aws/aws-sdk-go-v2/otelc/v2 => ../../../contrib/aws/aws-sdk-go-v2/otelc
	github.com/DataDog/dd-trace-go/contrib/aws/aws-sdk-go-v2/v2 => ../../../contrib/aws/aws-sdk-go-v2
	github.com/DataDog/dd-trace-go/contrib/aws/aws-sdk-go/otelc/v2 => ../../../contrib/aws/aws-sdk-go/otelc
	github.com/DataDog/dd-trace-go/contrib/aws/aws-sdk-go/v2 => ../../../contrib/aws/aws-sdk-go
	github.com/DataDog/dd-trace-go/contrib/aws/datadog-lambda-go/otelc/v2 => ../../../contrib/aws/datadog-lambda-go/otelc
	github.com/DataDog/dd-trace-go/contrib/aws/datadog-lambda-go/v2 => ../../../contrib/aws/datadog-lambda-go
	github.com/DataDog/dd-trace-go/contrib/cloud.google.com/go/pubsub.v1/otelc/v2 => ../../../contrib/cloud.google.com/go/pubsub.v1/otelc
	github.com/DataDog/dd-trace-go/contrib/cloud.google.com/go/pubsub.v1/v2 => ../../../contrib/cloud.google.com/go/pubsub.v1
	github.com/DataDog/dd-trace-go/contrib/cloud.google.com/go/pubsub.v2/otelc/v2 => ../../../contrib/cloud.google.com/go/pubsub.v2/otelc
	github.com/DataDog/dd-trace-go/contrib/cloud.google.com/go/pubsub.v2/v2 => ../../../contrib/cloud.google.com/go/pubsub.v2
	github.com/DataDog/dd-trace-go/contrib/cloudevents/sdk-go.v2/otelc/v2 => ../../../contrib/cloudevents/sdk-go.v2/otelc
	github.com/DataDog/dd-trace-go/contrib/cloudevents/sdk-go.v2/v2 => ../../../contrib/cloudevents/sdk-go.v2
	github.com/DataDog/dd-trace-go/contrib/confluentinc/confluent-kafka-go/kafka.v2/otelc/v2 => ../../../contrib/confluentinc/confluent-kafka-go/kafka.v2/otelc
	github.com/DataDog/dd-trace-go/contrib/confluentinc/confluent-kafka-go/kafka.v2/v2 => ../../../contrib/confluentinc/confluent-kafka-go/kafka.v2
	github.com/DataDog/dd-trace-go/contrib/confluentinc/confluent-kafka-go/kafka/otelc/v2 => ../../../contrib/confluentinc/confluent-kafka-go/kafka/otelc
	github.com/DataDog/dd-trace-go/contrib/confluentinc/confluent-kafka-go/kafka/v2 => ../../../contrib/confluentinc/confluent-kafka-go/kafka
	github.com/DataDog/dd-trace-go/contrib/connectrpc.com/connect.v2/otelc/v2 => ../../../contrib/connectrpc.com/connect.v2/otelc
	github.com/DataDog/dd-trace-go/contrib/connectrpc.com/connect.v2/v2 => ../../../contrib/connectrpc.com/connect.v2
	github.com/DataDog/dd-trace-go/contrib/connectrpc.com/connect/otelc/v2 => ../../../contrib/connectrpc.com/connect/otelc
	github.com/DataDog/dd-trace-go/contrib/connectrpc.com/connect/v2 => ../../../contrib/connectrpc.com/connect
	github.com/DataDog/dd-trace-go/contrib/database/sql/otelc/v2 => ../../../contrib/database/sql/otelc
	github.com/DataDog/dd-trace-go/contrib/database/sql/v2 => ../../../contrib/database/sql
	github.com/DataDog/dd-trace-go/contrib/elastic/go-elasticsearch.v6/otelc/v2 => ../../../contrib/elastic/go-elasticsearch.v6/otelc
	github.com/DataDog/dd-trace-go/contrib/elastic/go-elasticsearch.v6/v2 => ../../../contrib/elastic/go-elasticsearch.v6
	github.com/DataDog/dd-trace-go/contrib/gin-gonic/gin/otelc/v2 => ../../../contrib/gin-gonic/gin/otelc
	github.com/DataDog/dd-trace-go/contrib/gin-gonic/gin/v2 => ../../../contrib/gin-gonic/gin
	github.com/DataDog/dd-trace-go/contrib/go-chi/chi.v5/otelc/v2 => ../../../contrib/go-chi/chi.v5/otelc
	github.com/DataDog/dd-trace-go/contrib/go-chi/chi.v5/v2 => ../../../contrib/go-chi/chi.v5
	github.com/DataDog/dd-trace-go/contrib/go-chi/chi/otelc/v2 => ../../../contrib/go-chi/chi/otelc
	github.com/DataDog/dd-trace-go/contrib/go-chi/chi/v2 => ../../../contrib/go-chi/chi
	github.com/DataDog/dd-trace-go/contrib/go-redis/redis.v7/otelc/v2 => ../../../contrib/go-redis/redis.v7/otelc
	github.com/DataDog/dd-trace-go/contrib/go-redis/redis.v7/v2 => ../../../contrib/go-redis/redis.v7
	github.com/DataDog/dd-trace-go/contrib/go-redis/redis.v8/otelc/v2 => ../../../contrib/go-redis/redis.v8/otelc
	github.com/DataDog/dd-trace-go/contrib/go-redis/redis.v8/v2 => ../../../contrib/go-redis/redis.v8
	github.com/DataDog/dd-trace-go/contrib/go-redis/redis/otelc/v2 => ../../../contrib/go-redis/redis/otelc
	github.com/DataDog/dd-trace-go/contrib/go-redis/redis/v2 => ../../../contrib/go-redis/redis
	github.com/DataDog/dd-trace-go/contrib/go.mongodb.org/mongo-driver.v2/otelc/v2 => ../../../contrib/go.mongodb.org/mongo-driver.v2/otelc
	github.com/DataDog/dd-trace-go/contrib/go.mongodb.org/mongo-driver.v2/v2 => ../../../contrib/go.mongodb.org/mongo-driver.v2
	github.com/DataDog/dd-trace-go/contrib/go.mongodb.org/mongo-driver/otelc/v2 => ../../../contrib/go.mongodb.org/mongo-driver/otelc
	github.com/DataDog/dd-trace-go/contrib/go.mongodb.org/mongo-driver/v2 => ../../../contrib/go.mongodb.org/mongo-driver
	github.com/DataDog/dd-trace-go/contrib/go.uber.org/zap/otelc/v2 => ../../../contrib/go.uber.org/zap/otelc
	github.com/DataDog/dd-trace-go/contrib/go.uber.org/zap/v2 => ../../../contrib/go.uber.org/zap
	github.com/DataDog/dd-trace-go/contrib/gocql/gocql/otelc/v2 => ../../../contrib/gocql/gocql/otelc
	github.com/DataDog/dd-trace-go/contrib/gocql/gocql/v2 => ../../../contrib/gocql/gocql
	github.com/DataDog/dd-trace-go/contrib/gofiber/fiber.v2/otelc/v2 => ../../../contrib/gofiber/fiber.v2/otelc
	github.com/DataDog/dd-trace-go/contrib/gofiber/fiber.v2/v2 => ../../../contrib/gofiber/fiber.v2
	github.com/DataDog/dd-trace-go/contrib/gomodule/redigo/otelc/v2 => ../../../contrib/gomodule/redigo/otelc
	github.com/DataDog/dd-trace-go/contrib/gomodule/redigo/v2 => ../../../contrib/gomodule/redigo
	github.com/DataDog/dd-trace-go/contrib/google.golang.org/grpc/otelc/v2 => ../../../contrib/google.golang.org/grpc/otelc
	github.com/DataDog/dd-trace-go/contrib/google.golang.org/grpc/v2 => ../../../contrib/google.golang.org/grpc
	github.com/DataDog/dd-trace-go/contrib/gorilla/mux/otelc/v2 => ../../../contrib/gorilla/mux/otelc
	github.com/DataDog/dd-trace-go/contrib/gorilla/mux/v2 => ../../../contrib/gorilla/mux
	github.com/DataDog/dd-trace-go/contrib/gorm.io/gorm.v1/otelc/v2 => ../../../contrib/gorm.io/gorm.v1/otelc
	github.com/DataDog/dd-trace-go/contrib/gorm.io/gorm.v1/v2 => ../../../contrib/gorm.io/gorm.v1
	github.com/DataDog/dd-trace-go/contrib/graph-gophers/graphql-go/otelc/v2 => ../../../contrib/graph-gophers/graphql-go/otelc
	github.com/DataDog/dd-trace-go/contrib/graph-gophers/graphql-go/v2 => ../../../contrib/graph-gophers/graphql-go
	github.com/DataDog/dd-trace-go/contrib/graphql-go/graphql/otelc/v2 => ../../../contrib/graphql-go/graphql/otelc
	github.com/DataDog/dd-trace-go/contrib/graphql-go/graphql/v2 => ../../../contrib/graphql-go/graphql
	github.com/DataDog/dd-trace-go/contrib/hashicorp/vault/otelc/v2 => ../../../contrib/hashicorp/vault/otelc
	github.com/DataDog/dd-trace-go/contrib/hashicorp/vault/v2 => ../../../contrib/hashicorp/vault
	github.com/DataDog/dd-trace-go/contrib/jackc/pgx.v5/otelc/v2 => ../../../contrib/jackc/pgx.v5/otelc
	github.com/DataDog/dd-trace-go/contrib/jackc/pgx.v5/v2 => ../../../contrib/jackc/pgx.v5
	github.com/DataDog/dd-trace-go/contrib/julienschmidt/httprouter/otelc/v2 => ../../../contrib/julienschmidt/httprouter/otelc
	github.com/DataDog/dd-trace-go/contrib/julienschmidt/httprouter/v2 => ../../../contrib/julienschmidt/httprouter
	github.com/DataDog/dd-trace-go/contrib/k8s.io/client-go/otelc/v2 => ../../../contrib/k8s.io/client-go/otelc
	github.com/DataDog/dd-trace-go/contrib/k8s.io/client-go/v2 => ../../../contrib/k8s.io/client-go
	github.com/DataDog/dd-trace-go/contrib/labstack/echo.v4/otelc/v2 => ../../../contrib/labstack/echo.v4/otelc
	github.com/DataDog/dd-trace-go/contrib/labstack/echo.v4/v2 => ../../../contrib/labstack/echo.v4
	github.com/DataDog/dd-trace-go/contrib/labstack/echo.v5/otelc/v2 => ../../../contrib/labstack/echo.v5/otelc
	github.com/DataDog/dd-trace-go/contrib/labstack/echo.v5/v2 => ../../../contrib/labstack/echo.v5
	github.com/DataDog/dd-trace-go/contrib/log/slog/otelc/v2 => ../../../contrib/log/slog/otelc
	github.com/DataDog/dd-trace-go/contrib/log/slog/v2 => ../../../contrib/log/slog
	github.com/DataDog/dd-trace-go/contrib/net/http/otelc/v2 => ../../../contrib/net/http/otelc
	github.com/DataDog/dd-trace-go/contrib/net/http/v2 => ../../../contrib/net/http
	github.com/DataDog/dd-trace-go/contrib/opensearch-project/opensearch-go.v4/otelc/v2 => ../../../contrib/opensearch-project/opensearch-go.v4/otelc
	github.com/DataDog/dd-trace-go/contrib/opensearch-project/opensearch-go.v4/v2 => ../../../contrib/opensearch-project/opensearch-go.v4
	github.com/DataDog/dd-trace-go/contrib/os/otelc/v2 => ../../../contrib/os/otelc
	github.com/DataDog/dd-trace-go/contrib/redis/go-redis.v9/otelc/v2 => ../../../contrib/redis/go-redis.v9/otelc
	github.com/DataDog/dd-trace-go/contrib/redis/go-redis.v9/v2 => ../../../contrib/redis/go-redis.v9
	github.com/DataDog/dd-trace-go/contrib/redis/rueidis/otelc/v2 => ../../../contrib/redis/rueidis/otelc
	github.com/DataDog/dd-trace-go/contrib/redis/rueidis/v2 => ../../../contrib/redis/rueidis
	github.com/DataDog/dd-trace-go/contrib/rs/zerolog/otelc/v2 => ../../../contrib/rs/zerolog/otelc
	github.com/DataDog/dd-trace-go/contrib/rs/zerolog/v2 => ../../../contrib/rs/zerolog
	github.com/DataDog/dd-trace-go/contrib/segmentio/kafka-go/otelc/v2 => ../../../contrib/segmentio/kafka-go/otelc
	github.com/DataDog/dd-trace-go/contrib/segmentio/kafka-go/v2 => ../../../contrib/segmentio/kafka-go
	github.com/DataDog/dd-trace-go/contrib/sirupsen/logrus/otelc/v2 => ../../../contrib/sirupsen/logrus/otelc
	github.com/DataDog/dd-trace-go/contrib/sirupsen/logrus/v2 => ../../../contrib/sirupsen/logrus
	github.com/DataDog/dd-trace-go/contrib/twitchtv/twirp/otelc/v2 => ../../../contrib/twitchtv/twirp/otelc
	github.com/DataDog/dd-trace-go/contrib/twitchtv/twirp/v2 => ../../../contrib/twitchtv/twirp
	github.com/DataDog/dd-trace-go/contrib/twmb/franz-go/otelc/v2 => ../../../contrib/twmb/franz-go/otelc
	github.com/DataDog/dd-trace-go/contrib/twmb/franz-go/v2 => ../../../contrib/twmb/franz-go
	github.com/DataDog/dd-trace-go/contrib/valkey-io/valkey-go/otelc/v2 => ../../../contrib/valkey-io/valkey-go/otelc
	github.com/DataDog/dd-trace-go/contrib/valkey-io/valkey-go/v2 => ../../../contrib/valkey-io/valkey-go
	github.com/DataDog/dd-trace-go/contrib/valyala/fasthttp/otelc/v2 => ../../../contrib/valyala/fasthttp/otelc
	github.com/DataDog/dd-trace-go/contrib/valyala/fasthttp/v2 => ../../../contrib/valyala/fasthttp
	github.com/DataDog/dd-trace-go/instrumentation/testutils/containers/v2 => ../../../instrumentation/testutils/containers
	github.com/DataDog/dd-trace-go/instrumentation/testutils/grpc/v2 => ../../../instrumentation/testutils/grpc
	github.com/DataDog/dd-trace-go/orchestrion/all/v2 => ../../../orchestrion/all
	github.com/DataDog/dd-trace-go/otelc/all/v2 => ../../../otelc/all
	github.com/DataDog/dd-trace-go/v2 => ../../..
)
