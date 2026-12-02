package planrt

import "slices"

type Seal struct{ valid bool }

func Key() Seal { return Seal{valid: true} }

func (s Seal) Valid() bool { return s.valid }

const (
	MethodExec uint8 = iota + 1
	MethodScan
	MethodEach
	MethodReturning
	MethodReturningEach
)

const (
	EffectRead uint8 = 1 << iota
	EffectWrite
	EffectRowLock
	EffectAdvisoryLock
)

type Issuer struct{ Strict bool }

type EntryID struct{ _ byte }

type EffectIdentity struct{ _ byte }

type WriteEffect struct {
	ID        *EffectIdentity
	Target    PhysicalName
	Command   string
	Returning bool
}

type StatementEffects struct {
	Bits         uint8
	Writes       []WriteEffect
	WriteCTE     bool
	WriteRoutine bool
}

func (e StatementEffects) Returns(target PhysicalName) bool {
	for _, w := range e.Writes {
		if w.Target == target && w.Returning {
			return true
		}
	}
	return false
}

func (e StatementEffects) Clone() StatementEffects {
	e.Writes = slices.Clone(e.Writes)
	return e
}

type RoutineMeta struct {
	Signature string
	ReadOnly  bool
}

type FunctionGrant struct {
	Function  string
	Privilege string
}

type CompiledShape struct {
	ObservationKey string
	TableName      string
	Action         string
	FixedMethod    uint8
	Authority      *Issuer
	Key            string
	SQL            string
	Effects        uint8
	HasResult      bool
	UnscopedOnly   bool
	WriteEffects   StatementEffects
	Routines       []RoutineMeta
	FunctionGrants []FunctionGrant
}

func (s *CompiledShape) PermitsMethod(method uint8) bool {
	if s.FixedMethod != 0 {
		return s.FixedMethod == method
	}
	write := s.Effects&EffectWrite != 0
	rows := s.HasResult
	switch method {
	case MethodExec:
		return write && !rows
	case MethodScan, MethodEach:
		return !write && rows
	case MethodReturning, MethodReturningEach:
		return write && rows
	default:
		return false
	}
}
