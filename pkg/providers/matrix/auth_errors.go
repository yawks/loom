package matrix

import (
	"errors"
	"fmt"
	"net/http"
)

type matrixHTTPError struct {
	StatusCode int
	Body       string
}

func (e *matrixHTTPError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Body)
}

func (*Provider) RequiresReauthentication(err error) bool {
	var httpErr *matrixHTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusUnauthorized
}
