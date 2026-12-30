package collector

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/dsmithson/EngineeringActivity/internal/gitmirror"
	"github.com/dsmithson/EngineeringActivity/internal/store"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/microsoft/azure-devops-go-api/azuredevops/v7"
)

// Classify maps an error to a small, stable set of classes safe for logs and metric
// labels. Raw error messages are never used as labels.
func Classify(err error) string {
	if err == nil {
		return ""
	}
	var wrapped azuredevops.WrappedError
	var wrappedPtr *azuredevops.WrappedError
	status := 0
	if errors.As(err, &wrapped) && wrapped.StatusCode != nil {
		status = *wrapped.StatusCode
	} else if errors.As(err, &wrappedPtr) && wrappedPtr.StatusCode != nil {
		status = *wrappedPtr.StatusCode
	}
	var gitErr *gitmirror.ErrGit
	var pgErr *pgconn.PgError
	var netErr net.Error
	var cfg configError
	var gone massDeletionError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, store.ErrLocked):
		return "locked"
	case errors.As(err, &cfg):
		return "config"
	case errors.As(err, &gone):
		return "mass_deletion"
	case status == 401 || status == 403:
		return "auth"
	case status == 404:
		return "not_found"
	case status == 429:
		return "throttled"
	case status >= 500:
		return "upstream_5xx"
	case status >= 400:
		return "upstream_4xx"
	case errors.As(err, &gitErr):
		return "git"
	case errors.As(err, &pgErr):
		return "database"
	case errors.As(err, &netErr):
		return "network"
	default:
		return "other"
	}
}

type configError struct{ msg string }

func (e configError) Error() string { return e.msg }

// massDeletionError stops a full read that would mark a large part of the snapshot gone.
type massDeletionError struct{ gone, live int }

func (e massDeletionError) Error() string {
	return fmt.Sprintf("Azure DevOps no longer returns %d of %d work items in the snapshot, so nothing was written. "+
		"First check that the collector's credential can still read every area of the project. "+
		"If the items really were deleted, moved or are of a type no longer collected, run once with "+
		"--mode reconcile --sources work_items --confirm-mass-deletion", e.gone, e.live)
}

// operatorDetail is the message of errors written for operators, which never contain secrets
// or work item content, and "" for everything else.
func operatorDetail(err error) string {
	var cfg configError
	var gone massDeletionError
	if errors.As(err, &cfg) || errors.As(err, &gone) {
		return err.Error()
	}
	return ""
}
