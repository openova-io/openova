module github.com/openova-io/openova/tests/erasure-overlap

go 1.26.0

require (
	github.com/golang-jwt/jwt/v5 v5.3.1
	github.com/google/uuid v1.6.0
	github.com/lib/pq v1.10.9
	github.com/openova-io/openova/core/services/auth v0.0.0
	github.com/openova-io/openova/core/services/billing v0.0.0
	github.com/openova-io/openova/core/services/shared v0.0.0
)

require (
	github.com/klauspost/compress v1.21.0 // indirect
	github.com/nats-io/nats.go v1.37.0 // indirect
	github.com/nats-io/nkeys v0.4.8 // indirect
	github.com/nats-io/nuid v1.0.1 // indirect
	github.com/valkey-io/valkey-go v1.0.47 // indirect
	golang.org/x/crypto v0.62.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.45.0 // indirect
)

replace github.com/openova-io/openova/core/services/auth => ../../core/services/auth

replace github.com/openova-io/openova/core/services/billing => ../../core/services/billing

replace github.com/openova-io/openova/core/services/shared => ../../core/services/shared
