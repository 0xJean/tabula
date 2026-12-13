package tabula

import (
	"maps"
	"slices"
)

type ShapeEffects uint8

const (
	EffectRead ShapeEffects = 1 << iota
	EffectWrite
	EffectRowLock
	EffectAdvisoryLock
)

type ShapeField struct {
	Name, Type   string
	Nullable     bool
	AllowedTypes []string `json:",omitempty"`
}

type ShapeInput struct {
	Name, Type   string
	Scope        bool
	Secret       bool
	AllowedTypes []string `json:",omitempty"`
}

type ShapeAccess struct{ Relation, Command string }

type ShapeColumn struct {
	Relation, Name, Type string
	TypeMod              *int32 `json:",omitempty"`
}

type RoutineRequirement struct {
	Signature, ResultType                 string
	ReturnsSet, ReadOnly, SecurityDefiner bool
}

type KeyRequirement struct {
	Relation string
	Columns  []string
}

type ComparisonRequirement struct {
	Relation, Column         string
	WithRelation, WithColumn string `json:",omitempty"`
}

type StatementShape struct {
	Inputs              []ShapeInput
	Result              []ShapeField
	Effects             ShapeEffects
	Privileges          []DefinedPrivilege
	Access              []ShapeAccess
	PhysicalColumns     []ShapeColumn
	ForceRLS            []string
	SchemaUsage         []string
	AnyColumnSelect     []string
	AnyColumnUpdate     []string
	Routines            []RoutineRequirement
	Keys                []KeyRequirement         `json:",omitempty"`
	Comparisons         []ComparisonRequirement  `json:",omitempty"`
	UniqueMatches       []UniqueMatchRequirement `json:",omitempty"`
	Defaults            []DefaultRequirement     `json:",omitempty"`
	Conflicts           []ConflictRequirement    `json:",omitempty"`
	ReturningRelations  []string                 `json:",omitempty"`
	ResultLineage       []ResultLineage          `json:",omitempty"`
	UnscopedOnly        bool
	StructSQL           bool `json:",omitempty"`
	RelationFreeSummary bool `json:",omitempty"`
}

func appendKeyRequirements(dst []KeyRequirement, values ...KeyRequirement) []KeyRequirement {
	for _, v := range values {
		if !slices.ContainsFunc(dst, func(k KeyRequirement) bool { return k.Relation == v.Relation && slices.Equal(k.Columns, v.Columns) }) {
			v.Columns = slices.Clone(v.Columns)
			dst = append(dst, v)
		}
	}
	return dst
}

func (s StatementShape) Clone() StatementShape {
	s.Inputs = slices.Clone(s.Inputs)
	for i := range s.Inputs {
		s.Inputs[i].AllowedTypes = slices.Clone(s.Inputs[i].AllowedTypes)
	}
	s.Result = slices.Clone(s.Result)
	for i := range s.Result {
		s.Result[i].AllowedTypes = slices.Clone(s.Result[i].AllowedTypes)
	}
	s.Privileges = slices.Clone(s.Privileges)
	for i := range s.Privileges {
		s.Privileges[i].Columns = slices.Clone(s.Privileges[i].Columns)
	}
	s.Access = slices.Clone(s.Access)
	s.PhysicalColumns = slices.Clone(s.PhysicalColumns)
	for i, col := range s.PhysicalColumns {
		if col.TypeMod != nil {
			mod := *col.TypeMod
			s.PhysicalColumns[i].TypeMod = &mod
		}
	}
	s.ForceRLS = slices.Clone(s.ForceRLS)
	s.SchemaUsage = slices.Clone(s.SchemaUsage)
	s.AnyColumnSelect = slices.Clone(s.AnyColumnSelect)
	s.AnyColumnUpdate = slices.Clone(s.AnyColumnUpdate)
	s.Routines = slices.Clone(s.Routines)
	s.Keys = appendKeyRequirements(nil, s.Keys...)
	s.Comparisons = slices.Clone(s.Comparisons)
	cloneWriteRequirements(&s)
	return s
}

func cloneShape(s StatementShape) StatementShape { return s.Clone() }

func cloneShapeMap(m map[string]StatementShape) map[string]StatementShape {
	out := maps.Clone(m)
	for key, s := range out {
		out[key] = cloneShape(s)
	}
	return out
}

type UniqueMatchRequirement struct {
	Relation string
	Columns  []string
}

type DefaultRequirement struct {
	Relation        string
	Columns         []string
	IncludesOmitted bool     `json:",omitzero"`
	InsertColumns   []string `json:",omitempty"`
}

type ConflictRequirement struct {
	Relation, Constraint string
	Columns              []string
	DoUpdate             bool
}

type ResultLineage struct {
	Relation, Column, CastType string
}

func cloneWriteRequirements(s *StatementShape) {
	s.UniqueMatches = slices.Clone(s.UniqueMatches)
	for i := range s.UniqueMatches {
		s.UniqueMatches[i].Columns = slices.Clone(s.UniqueMatches[i].Columns)
	}
	s.Defaults = slices.Clone(s.Defaults)
	for i := range s.Defaults {
		s.Defaults[i].Columns = slices.Clone(s.Defaults[i].Columns)
		s.Defaults[i].InsertColumns = slices.Clone(s.Defaults[i].InsertColumns)
	}
	s.Conflicts = slices.Clone(s.Conflicts)
	for i := range s.Conflicts {
		s.Conflicts[i].Columns = slices.Clone(s.Conflicts[i].Columns)
	}
	s.ReturningRelations = slices.Clone(s.ReturningRelations)
	s.ResultLineage = slices.Clone(s.ResultLineage)
}
