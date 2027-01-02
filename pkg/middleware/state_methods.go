package middleware

// SetModelInput assigns the raw request payload destined for the model.
func (st *State) SetModelInput(v any) {
	if st == nil {
		return
	}
	st.ModelInput = v
}

// SetModelOutput assigns the raw response payload provided by the model layer.
func (st *State) SetModelOutput(v any) {
	if st == nil {
		return
	}
	st.ModelOutput = v
}

// SetValue stores arbitrary metadata on the state, ensuring the backing map exists.
// 票 40 #113：委托到加锁的 Set，避免裸 map 并发写 race。
func (st *State) SetValue(key string, value any) {
	st.Set(key, value)
}
