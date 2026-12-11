package store

import "context"

// FailEnvironmentUpdates makes every update of an Environment for which the
// SQL condition holds fail, until the returned function is called. The
// condition may refer to OLD and NEW, for example "NEW.phase = 'Running'".
// It exists for tests of how callers handle a write that fails.
func (s *Store) FailEnvironmentUpdates(ctx context.Context, when string) (restore func() error, err error) {
	_, err = s.db.ExecContext(ctx, `CREATE TRIGGER fail_environment_updates BEFORE UPDATE ON environments
		WHEN `+when+` BEGIN SELECT RAISE(FAIL, 'write refused by test'); END`)
	if err != nil {
		return nil, err
	}
	return func() error {
		_, err := s.db.ExecContext(ctx, "DROP TRIGGER fail_environment_updates")
		return err
	}, nil
}
