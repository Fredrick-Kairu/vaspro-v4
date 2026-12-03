package app

// SetFeedHook runs fn between the change feed's two reads, so a test can
// commit a write between them.
func SetFeedHook(s *Service, fn func()) { s.feedHook = fn }
