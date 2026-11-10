package config

import (
	"fmt"
	"os"
	"strings"

	"github.com/Savio09/gittok-ios-backend/internal/auth"
)

func loadAuth() (auth.Config, error) {
	c := auth.Config{Issuer: os.Getenv("CLERK_ISSUER"), Audience: os.Getenv("CLERK_AUDIENCE"), OperatorToken: os.Getenv("WALKTHROUGH_OPERATOR_TOKEN")}
	if raw := os.Getenv("CLERK_AUTHORIZED_PARTIES"); raw != "" {
		for _, origin := range strings.Split(raw, ",") {
			c.AuthorizedParties = append(c.AuthorizedParties, strings.TrimSpace(origin))
		}
	}
	switch os.Getenv("CLERK_ALLOW_MISSING_AZP") {
	case "", "false":
	case "true":
		c.AllowMissingAuthorizedParty = true
	default:
		return auth.Config{}, fmt.Errorf("CLERK_ALLOW_MISSING_AZP must be true or false")
	}
	if err := c.Validate(); err != nil {
		return auth.Config{}, err
	}
	return c, nil
}
