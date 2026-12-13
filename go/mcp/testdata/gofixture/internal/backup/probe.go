// Copyright 2026 Example
// SPDX-License-Identifier: Apache-2.0

package backup

import "os"

// After the os.IsNotExist migration this file no longer uses os, so the
// import must go or the package stops compiling.
func isMissing(err error) bool { return os.IsNotExist(err) }

var _ = isMissing
