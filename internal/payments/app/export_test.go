package app

// SetLiveCardProvider switches the provider new card payments use, as a
// change of PAYMENTS_CARD_PROVIDER would.
func (s *Service) SetLiveCardProvider(code string) {
	s.cardMu.Lock()
	defer s.cardMu.Unlock()
	s.liveCard = code
}
