package dto

import "github.com/dbulashev/dasha/internal/pkg/errs"

// Here, not in repository, so domain packages that cannot import repository can match it.
// Packages imported by config must use errs.ErrNotFound: dto imports config.
var ErrNotFound = errs.ErrNotFound
