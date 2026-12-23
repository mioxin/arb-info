package synthetic

// Start returns the opening snapshot and starts the fault schedule, as Run
// does.
func (f *Feed) Start() []byte {
	f.schedule(f.now())
	return f.Snapshot()
}

// Mid returns the true mid in cents.
func (f *Feed) Mid() int64 { return f.mid }

// Depth returns the number of true levels per side.
func (f *Feed) Depth() (bids, asks int) { return len(f.bids), len(f.asks) }

// Forget drops the control lines a caller of Step does not read.
func (f *Feed) Forget() { f.pending = f.pending[:0] }
