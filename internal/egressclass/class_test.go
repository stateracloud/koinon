// SPDX-License-Identifier: Apache-2.0

package egressclass_test

import (
	"fmt"
	"math/rand"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/agentenv"
	"github.com/stateracloud/koinon/internal/egressclass"
	"github.com/stateracloud/koinon/internal/testing/propseed"
)

// sim is an agent over time, as the reconciler and the sandbox rows see it: the sources of its active
// version and its links, and the home mark that RecordAgentSandbox and MarkHomePrivateData keep. A source
// reaches the sandbox only in a pass, so a pass is where the home can take private data in.
type sim struct {
	sources    []egressclass.Source
	mark       egressclass.HomeMark
	generation string
	homes      int
	// exposed is the truth: a pass gave the present home a source of private data, or the present home is
	// older than what the sim knows.
	exposed bool
	strict  bool
	level   agentenv.Level
	ceiling bool
	// backup is the database as a backup holds it: the sources and the mark at the time it was taken.
	backup struct {
		sources []egressclass.Source
		mark    egressclass.HomeMark
	}
}

// newSim is an agent with its first, empty home and no source.
func newSim() *sim {
	s := &sim{level: agentenv.LevelDefault}
	s.newEmptyHome()
	s.takeBackup()
	return s
}

func (s *sim) facts() egressclass.Facts {
	return egressclass.Facts{
		Sources: slices.Clone(s.sources), SourcesKnown: true, Home: s.mark.State(s.generation),
		Strict: s.strict, Level: s.level, UnrestrictedEnabled: s.ceiling,
	}
}

func (s *sim) class() egressclass.Class { return egressclass.Of(s.facts()).Class }

func (s *sim) add(src egressclass.Source) {
	if !slices.Contains(s.sources, src) {
		s.sources = append(s.sources, src)
	}
}

func (s *sim) remove(src egressclass.Source) {
	s.sources = slices.DeleteFunc(s.sources, func(x egressclass.Source) bool { return x == src })
}

// pass is one reconciler pass: the mark is written before the sources reach the sandbox.
func (s *sim) pass() {
	listed := len(s.sources) > 0
	s.mark = s.mark.Rendered(listed, s.generation)
	if listed {
		s.exposed = true
	}
}

// restart is a stop and a start, or a recreation that restores the home from a checkpoint of this
// generation: the generation stays.
func (s *sim) restart() { s.mark = s.mark.Recorded(s.generation, s.generation) }

// takeBackup is a backup of the database.
func (s *sim) takeBackup() {
	s.backup.sources, s.backup.mark = slices.Clone(s.sources), s.mark
}

// restoreDatabase is a restore of the database from the last backup: the sources and the mark go back to
// what the backup holds, and the restored install starts in restore hold, which forgets the clean marks.
// The sandbox runs on, so its home keeps what it read and its generation stays.
func (s *sim) restoreDatabase() {
	s.sources = slices.Clone(s.backup.sources)
	s.mark = s.backup.mark.DatabaseRestored()
}

// newEmptyHome is a recreation with no checkpoint to restore: the pass renders the sources into a new
// sandbox, whose ID the next observation records as a new generation.
func (s *sim) newEmptyHome() {
	s.pass()
	s.mark = s.mark.EmptyHomeStarts(len(s.sources) > 0)
	s.homes++
	old := s.generation
	s.generation = fmt.Sprintf("home-%d", s.homes)
	s.mark = s.mark.Recorded(old, s.generation)
	s.exposed = len(s.sources) > 0
}

var allKinds = []egressclass.SourceKind{
	egressclass.SourceCodeHost, egressclass.SourceRegistryConnection, egressclass.SourceMCPServer,
	egressclass.SourceConnector, egressclass.SourceSharedMemory, egressclass.SourceRemoteAgent,
	egressclass.SourceListedAgent, egressclass.SourceUnidentifiedSender,
}

var _ = Describe("the class of an agent", func() {
	DescribeTable("each source of private data, alone and taken away again",
		func(kind egressclass.SourceKind) {
			src := egressclass.Source{Kind: kind, Name: "the-source"}
			s := newSim()
			Expect(s.class()).To(Equal(egressclass.Open), "an agent with a new, empty home and no source")

			s.add(src)
			Expect(s.class()).To(Equal(egressclass.Listed), "the source alone")
			r := egressclass.Of(s.facts())
			Expect(r.Reasons).To(ContainElement(egressclass.Reason{Code: egressclass.ReasonSource, Source: src}))

			s.pass()
			s.remove(src)
			Expect(s.class()).To(Equal(egressclass.Listed), "the grant ended, the home keeps what the agent read")
			Expect(egressclass.Of(s.facts()).Reasons).To(ConsistOf(egressclass.Reason{Code: egressclass.ReasonHomeHeld}))

			s.restart()
			Expect(s.class()).To(Equal(egressclass.Listed), "after a restart")
			s.restoreDatabase()
			Expect(s.class()).To(Equal(egressclass.Listed), "after a restore of the database")
			s.restart()
			Expect(s.class()).To(Equal(egressclass.Listed), "after a recreation that restores the home")

			s.newEmptyHome()
			Expect(s.class()).To(Equal(egressclass.Open), "a new, empty home with no source")
		},
		func(kind egressclass.SourceKind) string { return string(kind) },
		Entry(nil, egressclass.SourceCodeHost),
		Entry(nil, egressclass.SourceRegistryConnection),
		Entry(nil, egressclass.SourceMCPServer),
		Entry(nil, egressclass.SourceConnector),
		Entry(nil, egressclass.SourceSharedMemory),
		Entry(nil, egressclass.SourceRemoteAgent),
		Entry(nil, egressclass.SourceListedAgent),
		Entry(nil, egressclass.SourceUnidentifiedSender),
	)

	It("takes listed when a fact is missing", func() {
		Expect(egressclass.Of(egressclass.Facts{}).Class).To(Equal(egressclass.Listed), "the zero facts")
		r := egressclass.Of(egressclass.Facts{SourcesKnown: false, Home: egressclass.HomeClean, Level: agentenv.LevelDefault})
		Expect(r.Class).To(Equal(egressclass.Listed))
		Expect(r.Reasons).To(ContainElement(egressclass.Reason{Code: egressclass.ReasonSourcesUnknown}))
		r = egressclass.Of(egressclass.Facts{SourcesKnown: true, Home: egressclass.HomeUnknown, Level: agentenv.LevelDefault})
		Expect(r.Class).To(Equal(egressclass.Listed))
		Expect(r.Reasons).To(ConsistOf(egressclass.Reason{Code: egressclass.ReasonHomeUnknown}))
		Expect(egressclass.HomeMark{}.State("home-1")).To(Equal(egressclass.HomeUnknown), "a row with no mark")
	})

	It("does not take a clean mark of another generation", func() {
		m := egressclass.HomeMark{}.EmptyHomeStarts(false).Recorded("", "home-1")
		Expect(m.State("home-1")).To(Equal(egressclass.HomeClean))
		Expect(m.State("home-2")).To(Equal(egressclass.HomeUnknown))
		m.Next = egressclass.MarkUnknown
		Expect(m.State("")).To(Equal(egressclass.HomeUnknown))
	})

	It("takes a home that is being made with no source as clean, and one with a source as held", func() {
		Expect(egressclass.HomeMark{}.EmptyHomeStarts(false).State("")).To(Equal(egressclass.HomeClean))
		Expect(egressclass.HomeMark{}.EmptyHomeStarts(false).Rendered(true, "").State("")).To(Equal(egressclass.HomeHeld))
		Expect(egressclass.HomeMark{}.State("")).To(Equal(egressclass.HomeUnknown), "a row from before the mark")
	})

	It("takes the home as unknown after a restore of a checkpoint of another generation", func() {
		m := egressclass.HomeMark{}.EmptyHomeStarts(false).Recorded("", "home-2")
		Expect(m.RestoreFrom("home-1", "home-2").State("home-2")).To(Equal(egressclass.HomeUnknown))
		Expect(m.RestoreFrom("home-2", "home-2").State("home-2")).To(Equal(egressclass.HomeClean))
	})

	It("keeps a source that was rendered while the new home was being made", func() {
		s := newSim()
		s.mark = s.mark.EmptyHomeStarts(false)
		s.add(egressclass.Source{Kind: egressclass.SourceCodeHost, Name: "github"})
		s.pass()
		s.remove(egressclass.Source{Kind: egressclass.SourceCodeHost, Name: "github"})
		s.mark = s.mark.Recorded(s.generation, "home-next")
		Expect(s.mark.State("home-next")).To(Equal(egressclass.HomeHeld))
	})

	Describe("the choice of an admin", func() {
		clean := egressclass.Facts{SourcesKnown: true, Home: egressclass.HomeClean, Level: agentenv.LevelDefault}
		private := clean
		private.Sources = []egressclass.Source{{Kind: egressclass.SourceCodeHost, Name: "github"}}

		It("makes an open agent stricter", func() {
			f := clean
			f.Strict = true
			r := egressclass.Of(f)
			Expect(r.Class).To(Equal(egressclass.Listed))
			Expect(r.Reasons).To(ConsistOf(egressclass.Reason{Code: egressclass.ReasonAdminStricter}))
		})

		It("opens an agent with private data only at the unrestricted level that the platform enabled", func() {
			f := private
			f.Level = agentenv.LevelUnrestricted
			Expect(egressclass.Of(f).Class).To(Equal(egressclass.Listed), "the platform did not enable the level")
			f.UnrestrictedEnabled = true
			r := egressclass.Of(f)
			Expect(r.Class).To(Equal(egressclass.Open))
			Expect(r.AdminOpened).To(BeTrue())
			Expect(r.Reasons).To(ContainElement(egressclass.Reason{Code: egressclass.ReasonAdminOpened}))
			f.Strict = true
			Expect(egressclass.Of(f).Class).To(Equal(egressclass.Listed), "stricter wins")
		})

		It("does not mark an agent that is open by its grants as opened by an admin", func() {
			f := clean
			f.Level, f.UnrestrictedEnabled = agentenv.LevelUnrestricted, true
			r := egressclass.Of(f)
			Expect(r.Class).To(Equal(egressclass.Open))
			Expect(r.AdminOpened).To(BeFalse())
		})
	})

	It("one more source never turns listed into open (property)", func() {
		propseed.ForEach(func(rng *rand.Rand) {
			base, more := newSim(), newSim()
			base.ceiling = rng.Intn(2) == 0
			more.ceiling = base.ceiling
			extra := egressclass.Source{Kind: allKinds[rng.Intn(len(allKinds))], Name: "the-extra-source"}
			start := rng.Intn(40)
			end := start + 1 + rng.Intn(40)
			// read: a pass rendered the extra source into the present home of the agent with one more source.
			read := false
			for step := range 80 {
				if step == start {
					more.add(extra)
				}
				if step == end {
					more.remove(extra)
				}
				// The same event on both agents.
				switch ev := rng.Intn(10); ev {
				case 0, 1:
					src := egressclass.Source{Kind: allKinds[rng.Intn(len(allKinds))], Name: fmt.Sprint("s", rng.Intn(3))}
					base.add(src)
					more.add(src)
				case 2, 3:
					if len(base.sources) > 0 {
						src := base.sources[rng.Intn(len(base.sources))]
						base.remove(src)
						more.remove(src)
					}
				case 4:
					base.pass()
					more.pass()
					read = read || slices.Contains(more.sources, extra)
				case 5:
					base.restart()
					more.restart()
				case 6:
					base.restoreDatabase()
					more.restoreDatabase()
				case 7:
					base.newEmptyHome()
					more.newEmptyHome()
					read = slices.Contains(more.sources, extra)
				case 8:
					lv := []agentenv.Level{agentenv.LevelOff, agentenv.LevelDefault, agentenv.LevelCustom, agentenv.LevelUnrestricted}[rng.Intn(4)]
					strict := rng.Intn(4) == 0
					base.level, more.level = lv, lv
					base.strict, more.strict = strict, strict
				case 9:
					base.takeBackup()
					more.takeBackup()
				}
				bc, mc := base.class(), more.class()
				if bc == egressclass.Listed {
					Expect(mc).To(Equal(egressclass.Listed), "step %d: the agent with one more source became open", step)
				}
				// The one more source keeps its effect until a new, empty home without it, unless an admin opened
				// the agent.
				opened := egressclass.Of(more.facts()).AdminOpened
				if (read || slices.Contains(more.sources, extra)) && !opened {
					Expect(mc).To(Equal(egressclass.Listed), "step %d: the agent read the source, its home is not new", step)
				}
				// The truth: an agent whose present home took a source in is listed, unless an admin opened it.
				for _, s := range []*sim{base, more} {
					if (s.exposed || len(s.sources) > 0) && !egressclass.Of(s.facts()).AdminOpened {
						Expect(s.class()).To(Equal(egressclass.Listed), "step %d: a home that held private data", step)
					}
				}
			}
		})
	})
})
