package domain

// The go-live checklist (task 8.5, OQ-42): what an account needs before
// it may have live API credentials.

// The checklist's items, in the order it shows them.
const (
	GoLiveKYCTier     = "kyc_tier"
	GoLiveFirstTopup  = "first_topup"
	GoLiveSenderID    = "sender_id"
	GoLiveCallbackURL = "callback_url"
)

// GoLiveFacts is what the checklist is worked out from: the account's
// tier, whether a real live top-up has been credited (the ledger), and
// whether a live webhook endpoint has passed its challenge (webhooks).
type GoLiveFacts struct {
	Tier         Tier
	LiveTopup    bool
	LiveEndpoint bool
}

// GoLiveItem is one line of the checklist.
type GoLiveItem struct {
	Key    string
	Done   bool
	Detail string
}

// GoLiveChecklist is the checklist, every item required.
type GoLiveChecklist struct {
	Items []GoLiveItem
}

// GoLive works the checklist out. The tier needs to be Starter or above
// (live SMS needs it); an unknown tier counts as not done. The sender ID
// is done: the account sends on VASPRO's shared one until its own (Phase
// 12).
func GoLive(f GoLiveFacts) GoLiveChecklist {
	tierDone := false
	if rank, ok := f.Tier.Rank(); ok {
		starter, _ := TierStarter.Rank()
		tierDone = rank >= starter
	}
	item := func(key string, done bool, todo, did string) GoLiveItem {
		if done {
			return GoLiveItem{Key: key, Done: true, Detail: did}
		}
		return GoLiveItem{Key: key, Detail: todo}
	}
	return GoLiveChecklist{Items: []GoLiveItem{
		item(GoLiveKYCTier, tierDone, "Verify your identity to reach the Starter tier.", "Your account's tier allows live use."),
		item(GoLiveFirstTopup, f.LiveTopup, "Top up your wallet with M-Pesa.", "Your wallet has been topped up."),
		item(GoLiveSenderID, true, "", "You send on VASPRO's shared sender ID; your own sender IDs come later."),
		item(GoLiveCallbackURL, f.LiveEndpoint, "Add a live webhook endpoint and pass its verification.", "A live webhook endpoint is verified."),
	}}
}

// Missing is the keys of the items not done, in order.
func (c GoLiveChecklist) Missing() []string {
	var out []string
	for _, i := range c.Items {
		if !i.Done {
			out = append(out, i.Key)
		}
	}
	return out
}

// Complete is every item done.
func (c GoLiveChecklist) Complete() bool { return len(c.Missing()) == 0 }

// GoLiveNotices are what to know before going live: live wallets have no
// auto-buy rule unless the client sets one (OQ-36), where sandbox ones
// start with one.
var GoLiveNotices = []string{
	"Live wallets have no auto-buy rule unless you set one, so a send with no tokens left is refused (BAL-4002).",
}
