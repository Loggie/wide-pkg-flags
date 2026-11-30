package flags

func (f *Flags) WaitRefresh() { f.wg.Wait() }
