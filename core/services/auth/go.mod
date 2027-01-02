module github.com/openova-io/openova/core/services/auth

go 1.26.0

require (
	github.com/DATA-DOG/go-sqlmock v1.5.2
	github.com/golang-jwt/jwt/v5 v5.3.1
	github.com/google/uuid v1.6.0
	github.com/lib/pq v1.10.9
	github.com/nats-io/nats.go v1.37.0
	github.com/openova-io/openova/core/services/shared v0.0.0
	github.com/valkey-io/valkey-go v1.0.47
	golang.org/x/crypto v0.62.0
)

require (
	github.com/klauspost/compress v1.21.0 // indirect
	github.com/nats-io/nkeys v0.4.8 // indirect
	github.com/nats-io/nuid v1.0.1 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.45.0 // indirect
)

replace github.com/openova-io/openova/core/services/shared => ../shared
