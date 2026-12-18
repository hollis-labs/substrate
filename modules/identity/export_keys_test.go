package identity

import "context"

// RetireRotatedForTest runs the hourly sweep's rotated-key step: keys whose overlap has
// ended are marked revoked and reported as KeyRevoked.
func (s *Service) RetireRotatedForTest(ctx context.Context) error { return s.retireRotatedKeys(ctx) }
