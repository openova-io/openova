package handlers

import (
	"fmt"
	"strings"
)

// deployStepPrefix begins the name of the step of an application of the order.
const deployStepPrefix = "Deploying "

// leftOutSentence is what the customer reads about an application of his order
// that this Sovereign installs nothing for, "" when it installs it. stepName is
// the application's step, which has its display name.
func leftOutSentence(product, stepName string) string {
	name := strings.TrimPrefix(stepName, deployStepPrefix)
	if _, retired := retiredProducts[product]; retired {
		return fmt.Sprintf("%s is no longer offered, so it was not installed. "+
			"The rest of your order goes on without it; ordering again does not change this.", name)
	}
	if _, ok := applicationOfProduct[product]; !ok {
		return refusedSentence(name)
	}
	return ""
}
