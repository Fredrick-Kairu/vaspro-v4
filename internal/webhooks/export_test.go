package webhooks

// HandleEvent is the fan-out consumer's handler, for tests.
var HandleEvent = (*Service).handleEvent
