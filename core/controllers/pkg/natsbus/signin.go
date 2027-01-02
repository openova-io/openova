package natsbus

import (
	"fmt"
	"os"
	"strings"

	"github.com/nats-io/nats.go"
)

// SignIn returns the options with which this program signs in to the message bus
// (SEC-664). NATS_USER is its account of docs/contracts/C3-bus-accounts.yaml and
// NATS_SIGNIN_FILE the file that holds the password, mounted from the secret
// store; a file that cannot be read fails the connect. A new password is a new
// file of a new Pod, so it is read once per connect. A refused sign-in is tried
// again like a lost connection: the account may be newer here than at the server.
// The inbox carries the account's name, the only inbox the server lets it read.
// Without NATS_SIGNIN_FILE the program connects without an account.
func SignIn() []nats.Option {
	user, file := os.Getenv("NATS_USER"), os.Getenv("NATS_SIGNIN_FILE")
	if file == "" {
		return nil
	}
	return []nats.Option{
		func(o *nats.Options) error {
			b, err := os.ReadFile(file) // #nosec G304 G703 -- the chart names the file
			if err != nil {
				return fmt.Errorf("the password of the bus account %q: %w", user, err)
			}
			o.User, o.Password = user, strings.TrimSpace(string(b))
			if o.User == "" || o.Password == "" {
				return fmt.Errorf("the bus account %q has no name or no password", user)
			}
			return nil
		},
		nats.CustomInboxPrefix("_INBOX_" + user),
		nats.IgnoreAuthErrorAbort(),
	}
}
