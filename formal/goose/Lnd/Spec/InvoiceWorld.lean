module
public import Lnd.Spec.InvoiceWaiters
@[expose] public section
/-
The core next to a store that can fail. A write that reports an error may have
been committed all the same, reads can fail, and the node can restart at any
point. The headline says that a lost acknowledgment can't lose a resolution or
an event of a client: an entry that is not marked stale agrees with the row.
-/
namespace InvFsm

structure World where
  /-- The state machine of the invoice. -/
  st : State
  /-- The stored row. -/
  db : Option Row
  /-- The memory set. -/
  mem : Option Row

/-- What the store returns from a write: the new row, or the part of it with the
HTLCs of one AMP set. The HTLCs that are missing in it did not change. -/
def View (seen full prev : Row) : Prop :=
  seen.state = full.state ∧ seen.state ≠ 0 ∧
  (∀ k rec, find seen.htlcs k = some rec → find full.htlcs k = some rec) ∧
  (seen.isPartial = true → ∀ k, find seen.htlcs k = none →
    find full.htlcs k = find prev.htlcs k)

/-- What the caller and the store may answer in a state, and the row after it.
Only the queries of this state machine change the row. -/
def Answers (db mem : Option Row) : State → Event → Option Row → Prop
  | .idle _, .start req, db' => req.Fine ∧ db' = db
  | .idle _, .tick _ _, db' => db' = db
  | .idle _, .unsubscribe _, db' => db' = db
  | .loading e _, .loaded res row _, db' =>
      db' = db ∧ (res = ResultOk → db = some row ∧ row.isPartial = false ∧ row.state ≠ 0) ∧
      (e.memory = true → res = ResultMissing → mem = some row)
  -- The rules refuse a keysend HTLC while a memory set collects.
  | .evaluating _ req, .evaluated row _, db' =>
      db' = db ∧ row.isPartial = false ∧
      (req.source = SourceSpontaneous → row.state = InvoiceOpen)
  -- An unknown result allows any row.
  | .adding .., .added res row _, db' =>
      (res = ResultOk → db = none ∧ db' = some row ∧ row.isPartial = false ∧ row.state ≠ 0) ∧
      (res ≠ ResultOk → res ≠ ResultUnknown → db' = db)
  | .writing .., .wrote res row _ _, db' =>
      (res = ResultOk → ∃ prev full, db = some prev ∧ db' = some full ∧ View row full prev) ∧
      (res ≠ ResultOk → res ≠ ResultUnknown → db' = db)
  | .removing .., .removed res _, db' => res = ResultOk → db' = none
  | _, _, _ => False

/-- The memory set changes only with `KeepSet` and `DropSet`. -/
def MemAfter (mem : Option Row) (ev : Event) (effs : List Effect) (mem' : Option Row) : Prop :=
  (Effect.keepSet ∈ effs → mem' = ev.row?) ∧
  (Effect.keepSet ∉ effs → Effect.dropSet ∉ effs → mem' = mem)

inductive Next (env : Env) : World → World → Prop where
  | step (w ev r db' mem') : Answers w.db w.mem w.st ev db' → step env w.st ev = some r →
      MemAfter w.mem ev r.2 mem' → Next env w ⟨r.1, db', mem'⟩
  /-- The row of a canceled invoice is deleted. It has no held HTLC. -/
  | collect (e r mem) : r.state = InvoiceCanceled → holdsAny r.htlcs = false →
      Next env ⟨.idle e, some r, mem⟩ ⟨.idle e, none, mem⟩
  /-- The caller forgets an entry with nothing left to do. -/
  | evict (e db mem) : e.quiet = true → Next env ⟨.idle e, db, mem⟩ ⟨.idle {}, db, mem⟩
  /-- The node restarts. The links hand in their HTLCs again later. -/
  | restart (w) : Next env w ⟨.idle {}, w.db, none⟩

/-- The worlds that can be reached with any row in the store at the start. -/
inductive Reach (env : Env) : World → Prop where
  | start (db) : Reach env ⟨.idle {}, db, none⟩
  | next (w w') : Reach env w → Next env w w' → Reach env w'

/-! ## The invariant -/

/-- Each held HTLC is accepted on the row. -/
def Backed (row : Option Row) (e : Entry) : Prop :=
  ∀ h ∈ e.holds, ∃ r rec, row = some r ∧ find r.htlcs h.key = some rec ∧
    rec.state = HtlcAccepted

/-- The clients know the state of the row, or the entry has not seen it yet. -/
def Told (db : Option Row) (e : Entry) : Prop :=
  e.fresh = false ∧ (e.told = 0 ∨ (∃ r, db = some r ∧ r.state = e.told) ∨
    (db = none ∧ e.told = InvoiceCanceled))

structure Core (db mem : Option Row) (e : Entry) : Prop where
  set : e.memory = true → Backed mem e
  clean : e.memory = true → e.unpaid = false
  row : e.memory = false → e.stale = false → Backed db e
  told : e.memory = false → e.stale = false → e.unpaid = false → Told db e

def Inv (db mem : Option Row) : State → Prop
  | .idle e => Core db mem e ∧ (e.stale = false → e.unpaid = false)
  | .loading e _ => Core db mem e
  | .evaluating e _ => Core db mem e ∧ e.stale = false ∧ e.unpaid = false
  | .adding e req _ => Core db mem e ∧ e.stale = false ∧ e.unpaid = false ∧
      (e.memory = true → ¬ (req.op = OpPay ∧ req.source = SourceSpontaneous))
  | .writing e req => Core db mem e ∧ e.stale = false ∧ e.memory = false ∧ req.op ≠ OpAdd
  | .removing e _ _ _ => e.memory = false

theorem core_empty (db mem) : Core db mem {} := by
  constructor <;> intros <;> simp_all [Backed, Told]

/-! ## Publish agrees with the row -/

theorem hold_backed (e : Entry) (r c) (full prev : Row) (v : View r full prev)
    (hb : r.isPartial = true → Backed (some prev) e) : Backed (some full) (e.resolve r c).1 := by
  intro h' hh
  simp only [Entry.resolve, List.mem_flatMap, List.mem_map] at hh
  obtain ⟨_, ⟨h, hm, rfl⟩, hh⟩ := hh
  unfold Entry.resolveHold at hh
  split at hh
  · rename_i rec hf
    split at hh
    · rename_i ha; simp only [List.mem_singleton] at hh; subst hh
      exact ⟨full, rec, rfl, v.2.2.1 _ _ hf, by simpa using ha⟩
    · split at hh <;> cases hh
  · rename_i hf; split at hh
    · rename_i hp; simp only [List.mem_singleton] at hh; subst hh
      obtain ⟨p, rec, h1, h2, h3⟩ := hb hp _ hm
      cases h1; exact ⟨full, rec, rfl, by rw [v.2.2.2 hp _ hf]; exact h2, h3⟩
    · cases hh

theorem view_self (r : Row) (h1 : r.isPartial = false) (h2 : r.state ≠ 0) : View r r r :=
  ⟨rfl, h2, fun _ _ h => h, fun h => by simp [h1] at h⟩

theorem Backed.congr {row} {a b : Entry} (h : Backed row a) (hh : b.holds = a.holds) :
    Backed row b := by unfold Backed; rw [hh]; exact h

theorem publish_backed (e : Entry) (r c env) (full prev : Row) (v : View r full prev)
    (hb : r.isPartial = true → Backed (some prev) e) :
    Backed (some full) (e.publish r c env).1 :=
  (hold_backed e r c full prev v hb).congr (publish_same e r c env).1

theorem tell_told (e : Entry) (r env) :
    (e.tell r env).1.fresh = false ∧ (e.tell r env).1.told = r.state := by
  unfold Entry.tell Entry.tellFresh Entry.tellState Entry.tellSets
  dsimp only
  repeat' split
  all_goals simp_all

theorem tell_keeps (e : Entry) (r env) :
    (e.tell r env).1.memory = e.memory ∧ (e.tell r env).1.stale = e.stale ∧
      (e.tell r env).1.unpaid = e.unpaid := by
  unfold Entry.tell Entry.tellFresh Entry.tellState Entry.tellSets
  dsimp only
  repeat' split
  all_goals simp

theorem publish_flags (e : Entry) (r c env) :
    (e.publish r c env).1.memory = e.memory ∧ (e.publish r c env).1.stale = e.stale ∧
      (e.publish r c env).1.unpaid = e.unpaid := by
  have hc : ((e.resolve r c).1.copyRow r).memory = e.memory ∧
      ((e.resolve r c).1.copyRow r).stale = e.stale ∧
      ((e.resolve r c).1.copyRow r).unpaid = e.unpaid := by
    unfold Entry.copyRow Entry.resolve; dsimp only; split <;> simp
  unfold Entry.publish; dsimp only; split
  · exact hc
  · have := tell_keeps ((e.resolve r c).1.copyRow r) r env
    exact ⟨this.1.trans hc.1, this.2.1.trans hc.2.1, this.2.2.trans hc.2.2⟩

theorem publish_told (e : Entry) (r c env) (hm : e.memory = false) :
    (e.publish r c env).1.fresh = false ∧ (e.publish r c env).1.told = r.state := by
  have hc : ((e.resolve r c).1.copyRow r).memory = e.memory := by
    unfold Entry.copyRow Entry.resolve; dsimp only; split <;> simp
  unfold Entry.publish; dsimp only; rw [hc, hm]; exact tell_told _ _ _

/-- After a publish of a row that is no memory set, the entry agrees with it. -/
theorem publish_core (e : Entry) (r c env) (full prev : Row) (mem) (v : View r full prev)
    (hm : e.memory = false) (hb : r.isPartial = true → Backed (some prev) e) :
    Core (some full) mem (e.publish r c env).1 := by
  have hf := publish_flags e r c env
  constructor
  · intro h; rw [hf.1, hm] at h; cases h
  · intro h; rw [hf.1, hm] at h; cases h
  · intro _ _; exact publish_backed e r c env full prev v hb
  · intro _ _ _; have := publish_told e r c env hm
    exact ⟨this.1, .inr (.inl ⟨full, rfl, by rw [this.2, v.1]⟩)⟩

/-! ## The ends of a step keep the invariant -/

theorem attach_flags (e : Entry) (h sub) :
    (e.attach h sub).memory = e.memory ∧ (e.attach h sub).stale = e.stale ∧
      (e.attach h sub).unpaid = e.unpaid ∧ (e.attach h sub).told = e.told ∧
      (e.attach h sub).fresh = e.fresh := by
  unfold Entry.attach Entry.hold; dsimp only; repeat' split
  all_goals simp

theorem attach_backed (e : Entry) (h : Htlc) (sub row) (r) (hr : row = some r)
    (hf : find r.htlcs h.key = some h) (ha : h.state = HtlcAccepted) (hb : Backed row e) :
    Backed row (e.attach h sub) := by
  have hold : Backed row (e.hold ⟨h.key, h.acceptHeight, h.deadline⟩) := by
    unfold Entry.hold; split
    · exact hb
    · intro x hx; rcases List.mem_append.1 hx with hx | hx
      · exact hb x hx
      · simp only [List.mem_singleton] at hx; subst hx; exact ⟨r, h, hr, hf, ha⟩
  unfold Entry.attach; dsimp only; split
  · exact hold
  · exact hold.congr rfl

theorem find_self {l k h} (hf : find l k = some h) : find l h.key = some h := by
  rw [find_key hf]; exact hf

/-- An idle entry is fine if it agrees with the row and has no unpaid row. -/
theorem inv_reply {db mem} {e : Entry} (req effs kind why) (hc : Core db mem e)
    (hu : e.stale = false → e.unpaid = false) : Inv db mem (reply e req effs kind why).1 :=
  ⟨hc, hu⟩

theorem inv_answer {db mem} {e : Entry} (req : Request) (effs h) (hc : Core db mem e)
    (hu : e.stale = false → e.unpaid = false)
    (hf : ∃ r, (if e.memory then mem else db) = some r ∧ find r.htlcs h.key = some h) :
    Inv db mem (answer e req effs h).1 := by
  unfold answer; repeat' split
  · rename_i ha; have ha : h.state = HtlcAccepted := by simpa using ha
    have fl := attach_flags e h req.sub
    obtain ⟨r, h1, h2⟩ := hf
    refine ⟨⟨?_, ?_, ?_, ?_⟩, ?_⟩
    · intro hm; rw [fl.1] at hm; simp only [hm, ite_true] at h1
      exact attach_backed e h _ _ r h1 h2 ha (hc.set hm)
    · rw [fl.1, fl.2.2.1]; exact hc.clean
    · intro hm hs; rw [fl.1] at hm; rw [fl.2.1] at hs
      simp only [hm, Bool.false_eq_true, ite_false] at h1
      exact attach_backed e h _ _ r h1 h2 ha (hc.row hm hs)
    · intro hm hs hn; rw [fl.1] at hm; rw [fl.2.1] at hs; rw [fl.2.2.1] at hn
      have := hc.told hm hs hn
      unfold Told; rw [fl.2.2.2.1, fl.2.2.2.2]; exact this
    · rw [fl.2.1, fl.2.2.1]; exact hu
  · exact ⟨hc, hu⟩
  · exact ⟨hc, hu⟩

theorem inv_conclude {db mem} {e : Entry} (req : Request) (effs why) (row : Row)
    (hc : Core db mem e) (hu : e.stale = false → e.unpaid = false)
    (hf : ∀ k h, find row.htlcs k = some h → ∃ r, (if e.memory then mem else db) = some r ∧
      find r.htlcs k = some h) : Inv db mem (conclude e req effs row why).1 := by
  unfold conclude; dsimp only; repeat' split
  all_goals first
    | exact ⟨hc, hu⟩
    | (rename_i h hh; exact inv_answer _ _ _ hc hu (hf _ _ (find_self hh)))

theorem inv_issue {db mem} {e : Entry} (req : Request) (effs) (hc : Core db mem e)
    (hs : e.stale = false) (hm : e.memory = false) (hu : req.op = OpAdd → e.unpaid = false) :
    Inv db mem (issue e req effs).1 := by
  unfold issue; split
  · rename_i ho; exact ⟨hc, hs, hu (by simpa using ho), fun h => by rw [hm] at h; cases h⟩
  · rename_i ho; exact ⟨hc, hs, hm, by simpa using ho⟩

theorem inv_without {db mem} {e : Entry} (req : Request) (effs) (hc : Core db mem e)
    (hu : e.stale = false → e.unpaid = false) (hm : e.memory = false)
    (hs : req.own = false → e.stale = false) (fine : req.Fine) (hadd : req.op = OpAdd → e.stale = false) :
    Inv db mem (without e req effs).1 := by
  unfold without; split
  · rename_i ho
    have hs' : e.stale = false := by
      simp only [Bool.or_eq_true, Bool.and_eq_true, beq_iff_eq] at ho
      rcases ho with ho | ⟨ho, _⟩
      · exact hadd ho
      · exact hs (by simp [Request.own, fine (.inr ho), ho, OpPay, OpTimeout, OpRefresh])
    exact ⟨hc, hs', hu hs', fun h => by rw [hm] at h; cases h⟩
  · repeat' split
    all_goals exact ⟨hc, hu⟩

theorem inv_begin {db mem} {e : Entry} (req : Request) (hc : Core db mem e)
    (hu : e.stale = false → e.unpaid = false) (fine : req.Fine) :
    Inv db mem (begin_ e req).1 := by
  unfold begin_; split
  · exact hc
  · rename_i h; simp only [Bool.or_eq_true, not_or, Bool.not_eq_true] at h
    split
    · exact inv_without _ _ hc hu h.1.1.1.2 (fun _ => h.1.1.1.1) fine (fun _ => h.1.1.1.1)
    · exact inv_issue _ _ hc h.1.1.1.1 h.1.1.1.2 (fun _ => hu h.1.1.1.1)

/-! ## Each step keeps the invariant -/

theorem Core.congr {db mem} {a b : Entry} (hc : Core db mem a) (h1 : b.holds = a.holds)
    (h2 : b.memory = a.memory) (h3 : b.stale = a.stale) (h4 : b.unpaid = a.unpaid)
    (h5 : b.told = a.told) (h6 : b.fresh = a.fresh) : Core db mem b := by
  constructor
  · intro h; rw [h2] at h; exact (hc.set h).congr h1
  · rw [h2, h4]; exact hc.clean
  · intro hm hs; rw [h2] at hm; rw [h3] at hs; exact (hc.row hm hs).congr h1
  · intro hm hs hu; rw [h2] at hm; rw [h3] at hs; rw [h4] at hu
    have := hc.told hm hs hu; unfold Told; rw [h5, h6]; exact this

/-- A stale entry with no memory set claims nothing. -/
theorem core_stale {db mem} (e : Entry) (hs : e.stale = true)
    (hb : e.memory = true → Backed mem e) (hu : e.memory = true → e.unpaid = false) :
    Core db mem e :=
  ⟨hb, hu, fun _ h => absurd (hs.symm.trans h) (by decide),
    fun _ h => absurd (hs.symm.trans h) (by decide)⟩

theorem due_fine (e : Entry) (now height) : (e.due now height).Fine := by
  unfold Entry.due Entry.dueInvoice Request.Fine; repeat' split
  all_goals simp [OpRefresh, OpLook, OpPay, OpTimeout, OpCancel]

theorem inv_detach {db mem} {e : Entry} (sub) (h : Inv db mem (.idle e)) :
    Inv db mem (.idle (e.detach sub)) := ⟨h.1.congr rfl rfl rfl rfl rfl rfl, h.2⟩

theorem settleDoubt_flags (e : Entry) (r) :
    (settleDoubt e r).memory = false ∧ (settleDoubt e r).stale = false := by
  unfold settleDoubt; dsimp only; split <;> simp

theorem inv_found (e : Entry) (req : Request) (r env mem) (h1 : r.isPartial = false)
    (h2 : r.state ≠ 0) : Inv (some r) mem (found e req r env).1 := by
  have hs := settleDoubt_flags e r
  have hc : Core (some r) mem (foundRow (settleDoubt e r) e.memory r env).1 :=
    publish_core _ r _ env r r mem (view_self r h1 h2) hs.1 (fun h => by rw [h1] at h; cases h)
  have hf : (foundRow (settleDoubt e r) e.memory r env).1.memory = false ∧
      (foundRow (settleDoubt e r) e.memory r env).1.stale = false ∧
      (foundRow (settleDoubt e r) e.memory r env).1.unpaid = false := by
    have := publish_flags { settleDoubt e r with unpaid := false, cause := ReasonNone } r
      (if (settleDoubt e r).cause == ReasonNone then ReasonCanceled else (settleDoubt e r).cause) env
    exact ⟨this.1.trans hs.1, this.2.1.trans hs.2, this.2.2⟩
  unfold found; dsimp only; split
  · exact hs.1
  revert hc hf; generalize foundRow (settleDoubt e r) e.memory r env = p; intro hc hf
  repeat' split
  · exact ⟨hc, fun _ => hf.2.2⟩
  · rename_i h hh
    refine inv_answer _ _ _ hc (fun _ => hf.2.2) ⟨r, ?_, find_self hh⟩
    simp [hf.1]
  · exact ⟨hc, fun _ => hf.2.2⟩
  · exact inv_issue _ _ hc hf.2.1 hf.1 (fun _ => hf.2.2)

theorem step_inv (env : Env) (db mem db' mem') (s : State) (ev : Event) (r : Step)
    (inv : Inv db mem s) (fine : s.req.Fine) (ans : Answers db mem s ev db')
    (hmem : MemAfter mem ev r.2 mem') (h : step env s ev = some r) : Inv db' mem' r.1 := by
  have hrep : ∀ (e' : Entry) q k w, Effect.keepSet ∉ (reply e' q [] k w).2 ∧
      Effect.dropSet ∉ (reply e' q [] k w).2 := by
    intro e' q k w; unfold reply; split <;> simp
  have hans : ∀ (e' : Entry) q x, Effect.keepSet ∉ (answer e' q [] x).2 ∧
      Effect.dropSet ∉ (answer e' q [] x).2 := by
    intro e' q x; unfold answer; repeat' split
    all_goals exact hrep _ _ _ _
  cases s with
  | idle e =>
    -- An idle entry starts with a query, and the memory set stays.
    have beg : ∀ (q : Request), Effect.keepSet ∉ (begin_ e q).2 ∧
        Effect.dropSet ∉ (begin_ e q).2 := by
      intro q; unfold begin_ without issue reply; repeat' split
      all_goals simp
    cases ev <;> simp only [step, onIdle, reduceCtorEq] at h <;> simp only [Answers] at ans
    · cases h; rw [ans.2, hmem.2 (beg _).1 (beg _).2]; exact inv_begin _ inv.1 inv.2 ans.1
    · subst ans; split at h <;> cases h
      · rw [hmem.2 (by simp) (by simp)]; exact inv
      · rw [hmem.2 (beg _).1 (beg _).2]; exact inv_begin _ inv.1 inv.2 (due_fine _ _ _)
    · cases h; subst ans; rw [hmem.2 (by simp) (by simp)]; exact inv_detach _ inv
  | loading e req =>
    cases ev <;> simp only [step, onLoading, reduceCtorEq] at h <;> simp only [Answers] at ans
    rename_i res row now
    obtain ⟨hd, hok, hms⟩ := ans; subst hd
    split at h
    · rename_i hr; have ho := hok (by simpa using hr); cases h
      rw [ho.1]; exact inv_found _ _ _ _ _ ho.2.1 ho.2.2
    split at h
    · rename_i hr; have hr : res = ResultMissing := by simpa using hr
      cases h; revert hmem; unfold missing; dsimp only; split
      · intro _; split
        · exact ⟨core_empty _ _, rfl, rfl⟩
        · exact inv_without _ _ (core_empty _ _) (fun _ => rfl) rfl (fun _ => rfl) fine
            (fun _ => rfl)
      · rename_i hm; have hm : e.memory = true := by simpa using hm
        have hb := inv.set hm
        have hset := hms hm hr
        have hc : Core db' mem
            { e with stale := false, fails := 0, cause := ReasonNone, fresh := false } :=
          ⟨fun _ => hb.congr rfl, inv.clean, fun h => by simp [hm] at h,
            fun h => by simp [hm] at h⟩
        repeat' split
        · intro hmem; rw [hmem.2 (hrep _ _ _ _).1 (hrep _ _ _ _).2]
          exact ⟨hc, fun _ => inv.clean hm⟩
        · intro hmem; rw [hmem.2 (hrep _ _ _ _).1 (hrep _ _ _ _).2]
          exact ⟨hc, fun _ => inv.clean hm⟩
        · rename_i x hx; intro hmem; rw [hmem.2 (hans _ _ _).1 (hans _ _ _).2]
          refine inv_answer _ _ _ hc (fun _ => inv.clean hm) ⟨row, ?_, find_self hx⟩
          simp [hm, hset]
        · intro hmem; rw [hmem.2 (hrep _ _ _ _).1 (hrep _ _ _ _).2]
          exact ⟨hc, fun _ => inv.clean hm⟩
        · intro hmem; rw [hmem.2 (by simp) (by simp)]; exact ⟨hc, rfl, inv.clean hm⟩
    · cases h; rw [hmem.2 (hrep _ _ _ _).1 (hrep _ _ _ _).2]
      exact ⟨core_stale _ rfl (fun hm => (inv.set hm).congr rfl) inv.clean, fun h => by
        simp [Entry.failed] at h⟩
  | evaluating e req =>
    cases ev <;> simp only [step, onEvaluating, reduceCtorEq] at h <;> simp only [Answers] at ans
    rename_i row why
    obtain ⟨hd, hw, hsp⟩ := ans; subst hd
    obtain ⟨hc, hs, hu⟩ := inv
    split at h
    · rename_i ho; have ho : row.state ≠ InvoiceOpen := by simpa using ho
      cases h; rw [hmem.2 (by simp) (by simp)]
      exact ⟨hc, hs, hu, fun _ h => ho (hsp h.2)⟩
    have hf := publish_flags { e with memory := true } row why env
    split at h
    · cases h
      have hk : Effect.keepSet ∈ (conclude (Entry.publish { e with memory := true } row why env).1
          req ((Entry.publish { e with memory := true } row why env).2 ++ [.keepSet]) row why).2 := by
        obtain ⟨more, h1, _⟩ := tail_conclude (Entry.publish { e with memory := true } row why env).1
          req ((Entry.publish { e with memory := true } row why env).2 ++ [.keepSet]) row why
        rw [h1]; simp
      rw [hmem.1 hk]
      have hst : row.state ≠ 0 := by
        rename_i ho _; have ho : row.state = InvoiceOpen := by simpa using ho
        rw [ho]; decide
      have hb := publish_backed { e with memory := true } row why env row row
        (view_self row hw hst) (fun h => by rw [hw] at h; cases h)
      refine inv_conclude _ _ _ row ⟨fun _ => hb, fun _ => hf.2.2.trans hu, ?_, ?_⟩
        (fun _ => hf.2.2.trans hu) (fun k x hx => ⟨row, ?_, hx⟩)
      · intro h; rw [hf.1] at h; cases h
      · intro h; rw [hf.1] at h; cases h
      · rw [hf.1]; rfl
    · rename_i hn; cases h
      -- Nothing is held, so the reply can't be "held" either.
      have hn : holdsAny row.htlcs = false := by simpa using hn
      unfold conclude; dsimp only; repeat' split
      all_goals first
        | exact ⟨core_empty _ _, fun _ => rfl⟩
        | (rename_i x hx
           have hx : x.state ≠ HtlcAccepted := by
             have hm := List.mem_of_find?_eq_some hx
             simp only [holdsAny, List.any_eq_false] at hn; simpa using hn x hm
           unfold answer; rw [ite_eq_right (by simpa using hx)]
           split <;> exact ⟨core_empty _ _, fun _ => rfl⟩)
  | adding e req w =>
    cases ev <;> simp only [step, onAdding, reduceCtorEq] at h <;> simp only [Answers] at ans
    rename_i res row now
    obtain ⟨hok, hno⟩ := ans
    obtain ⟨hc, hs, hu, hsp⟩ := inv
    split at h
    · rename_i ho; simp only [Bool.and_eq_true, beq_iff_eq] at ho; cases h
      have hm : e.memory = false := by
        cases hm : e.memory
        · rfl
        · exact absurd ho.2 (hsp hm)
      have hn := hok ho.1
      -- Nothing was held without a row.
      have hb : Backed db' e := by
        intro h hh; obtain ⟨r, _, h1, _⟩ := hc.row hm hs h hh
        rw [hn.1] at h1; cases h1
      refine inv_issue _ _ ⟨?_, ?_, fun _ _ => hb.congr rfl, ?_⟩ hs hm ?_
      · intro h; rw [show _ = _ from hm] at h; cases h
      · intro h; rw [show _ = _ from hm] at h; cases h
      · intro _ _ h; cases h
      · intro h; rw [ho.2.1] at h; exact absurd h (by decide)
    split at h
    · rename_i hr; have ho := hok (by simpa using hr); cases h; rw [ho.2.1]
      have hf := publish_flags { e with memory := false, fresh := true } row w env
      refine inv_conclude _ _ _ row (publish_core _ row w env row row _
        (view_self row ho.2.2.1 ho.2.2.2) rfl (fun h => by rw [ho.2.2.1] at h; cases h))
        (fun _ => hf.2.2.trans hu) (fun k x hx => ⟨row, ?_, hx⟩)
      rw [hf.1]; rfl
    split at h
    · rename_i h1 h2
      have hd := hno (by simpa using h1) (by simpa using h2); subst hd
      by_cases hm : e.memory = true
      · simp only [hm, ite_true] at h
        split at h <;> cases h <;> exact ⟨core_empty _ _, fun _ => rfl⟩
      · simp only [hm, Bool.false_eq_true, ite_false] at h
        have hc' : Core db' mem' e := ⟨fun h => absurd h hm, hc.clean, hc.row, hc.told⟩
        split at h <;> cases h <;> exact ⟨hc', fun _ => hu⟩
    · cases h; rw [hmem.2 (hrep _ _ _ _).1 (hrep _ _ _ _).2]
      refine ⟨core_stale _ rfl ?_ ?_, fun h => by simp [Entry.failed] at h⟩
      · split
        · exact fun hm => (hc.set hm).congr rfl
        · exact fun hm => (hc.set hm).congr rfl
      · split
        · intro hm; have := hsp hm; simp only [Entry.failed]
          rw [Bool.eq_false_iff]; simpa using this
        · exact hc.clean
  | writing e req =>
    cases ev <;> simp only [step, onWriting, reduceCtorEq] at h <;> simp only [Answers] at ans
    rename_i res row done now
    obtain ⟨hok, hno⟩ := ans
    obtain ⟨hc, hs, hm, hadd⟩ := inv
    split at h
    · rename_i hr; obtain ⟨prev, full, h1, h2, v⟩ := hok (by simpa using hr)
      split at h
      · cases h; exact hm
      · cases h; subst h1; rw [h2]
        have hf := publish_flags { e with unpaid := false } row done.why env
        have hp := publish_core { e with unpaid := false } row done.why env full prev mem' v hm
          (fun _ => (hc.row hm hs).congr rfl)
        refine inv_conclude _ _ _ row ?_ ?_ (fun k x hx => ⟨full, ?_, v.2.2.1 _ _ hx⟩)
        · split
          · exact core_stale _ rfl (fun h => absurd ((hf.1.trans hm).symm.trans h) (by decide))
              (fun _ => hf.2.2)
          · exact hp
        · split
          · intro _; exact hf.2.2
          · intro _; exact hf.2.2
        · have : ∀ b : Bool, (if b then
              (Entry.publish { e with unpaid := false } row done.why env).1.failed now env
              else (Entry.publish { e with unpaid := false } row done.why env).1).memory = false := by
            intro b; cases b <;> exact hf.1.trans hm
          rw [this]; rfl
    split at h
    · split at h <;> cases h <;> exact hm
    · rename_i h1 h2; have h1 : res ≠ ResultOk := by simpa using h1
      have h2 : e.unpaid = false := by simpa using h2
      have hun : ∀ q, (Entry.unsure { e with cause := done.why } q).memory = false := by
        intro q; unfold Entry.unsure Entry.hold; repeat' split
        all_goals exact hm
      have hc' : Core db' mem' (if (res == ResultUnknown || req.own) = true then
          ({ e with cause := done.why }.unsure req).failed now env else e) := by
        split
        · exact core_stale _ rfl (fun h => absurd ((hun req).symm.trans h) (by decide))
            (fun h => absurd ((hun req).symm.trans h) (by decide))
        · rename_i ho; simp only [Bool.or_eq_true, not_or, beq_iff_eq] at ho
          rw [hno h1 ho.1]
          exact ⟨fun h => absurd (hm.symm.trans h) (by decide), hc.clean, hc.row, hc.told⟩
      have hu' : (if (res == ResultUnknown || req.own) = true then
          ({ e with cause := done.why }.unsure req).failed now env else e).stale = false →
          (if (res == ResultUnknown || req.own) = true then
          ({ e with cause := done.why }.unsure req).failed now env else e).unpaid = false := by
        split
        · intro h; simp [Entry.failed] at h
        · exact fun _ => h2
      split at h <;> cases h
      · refine inv_without _ _ hc' hu' ?_ ?_ fine (fun h => absurd h hadd)
        · split
          · exact hun req
          · exact hm
        · intro ho; rename_i hr; have hr : res = ResultMissing := by simpa using hr
          rw [ite_eq_right (by simp [ho, hr, ResultMissing, ResultUnknown])]; exact hs
      · exact ⟨hc', hu'⟩
  | removing e req k w =>
    cases ev <;> simp only [step, onRemoving, reduceCtorEq] at h <;> simp only [Answers] at ans
    repeat' split at h
    all_goals cases h
    · exact ⟨core_stale _ rfl (fun h => absurd ((show e.memory = false from inv).symm.trans h)
        (by decide)) (fun h => absurd ((show e.memory = false from inv).symm.trans h)
        (by decide)), fun h => by simp [Entry.failed] at h⟩
    · exact ⟨core_empty _ _, fun _ => rfl⟩
    · exact inv_without _ _ (core_empty _ _) (fun _ => rfl) rfl (fun _ => rfl) fine
        (fun _ => rfl)

/-- A step serves the same request on, or none. -/
def Same (q : Request) (t : Step) : Prop := t.1.req = q ∨ t.1.req = {}

theorem same_answer (e req effs h) : Same req (answer e req effs h) := by
  unfold answer reply; repeat' split
  all_goals exact .inr rfl
theorem same_issue (e req effs) : Same req (issue e req effs) := by
  unfold issue; split <;> exact .inl rfl
theorem same_without (e req effs) : Same req (without e req effs) := by
  unfold without reply; repeat' split
  all_goals first | exact .inl rfl | exact .inr rfl
theorem same_conclude (e req effs r why) : Same req (conclude e req effs r why) := by
  unfold conclude; dsimp only; repeat' split
  all_goals first | exact same_answer _ _ _ _ | exact .inr rfl
theorem same_begin (e req) : Same req (begin_ e req) := by
  unfold begin_; repeat' split
  · exact .inl rfl
  · exact same_without _ _ _
  · exact same_issue _ _ _
theorem same_found (e req r env) : Same req (found e req r env) := by
  unfold found; dsimp only; repeat' split
  all_goals first
    | exact .inl rfl | exact .inr rfl | exact same_answer _ _ _ _ | exact same_issue _ _ _
theorem same_missing (e req set) : Same req (missing e req set) := by
  unfold missing; dsimp only; repeat' split
  all_goals first
    | exact .inl rfl | exact .inr rfl | exact same_answer _ _ _ _ | exact same_without _ _ _

theorem Same.fine {q t} (h : Same q t) (hq : q.Fine) : t.1.req.Fine := by
  rcases h with h | h <;> rw [h]
  · exact hq
  · exact fun _ => rfl

theorem step_fine (env : Env) (s : State) (ev : Event) (r : Step) (fine : s.req.Fine)
    (hq : ∀ req, ev = .start req → req.Fine) (h : step env s ev = some r) : r.1.req.Fine := by
  cases s with
  | idle e =>
    cases ev <;> simp only [step, onIdle, reduceCtorEq] at h
    · cases h; exact (same_begin _ _).fine (hq _ rfl)
    · split at h <;> cases h
      · exact fun _ => rfl
      · exact (same_begin _ _).fine (due_fine _ _ _)
    · cases h; exact fun _ => rfl
  | _ =>
    refine Same.fine (q := State.req _) ?_ fine
    cases ev <;> simp only [step, onLoading, onEvaluating, onAdding, onWriting, onRemoving,
      reduceCtorEq] at h
    all_goals (repeat' split at h) <;> cases h
    all_goals first
      | exact .inl rfl | exact .inr rfl | exact same_found _ _ _ _ | exact same_missing _ _ _
      | exact same_conclude _ _ _ _ _ | exact same_issue _ _ _ | exact same_without _ _ _

/-! ## Reachable worlds -/

structure Good (w : World) : Prop where
  inv : Inv w.db w.mem w.st
  ok : w.st.inv.Ok
  fine : w.st.req.Fine

theorem quiet_facts {e : Entry} (h : e.quiet = true) : e.holds = [] := by
  unfold Entry.quiet at h; repeat' split at h
  all_goals simp_all

theorem next_good (env : Env) (w w' : World) (g : Good w) (n : Next env w w') : Good w' := by
  have empty : ∀ db mem, Good ⟨.idle {}, db, mem⟩ := fun _ _ =>
    ⟨⟨core_empty _ _, fun _ => rfl⟩, ok_empty, fun _ => rfl⟩
  cases n with
  | step _ ev r db' mem' ans hs hm =>
    refine ⟨step_inv env _ _ _ _ _ ev r g.inv g.fine ans hm hs, step_ok env _ ev r g.ok hs, ?_⟩
    refine step_fine env _ ev r g.fine ?_ hs
    intro req hq; subst hq
    cases hst : w.st <;> rw [hst] at ans <;> simp only [Answers] at ans
    exact ans.1
  | collect e r mem hc hn =>
    refine ⟨⟨⟨g.inv.1.set, g.inv.1.clean, ?_, ?_⟩, g.inv.2⟩, g.ok, g.fine⟩
    · intro hm hs h hh
      obtain ⟨r', rec, h1, h2, h3⟩ := g.inv.1.row hm hs h hh
      cases h1; simp only [holdsAny, List.any_eq_false] at hn
      exact absurd h3 (by simpa using hn rec (List.mem_of_find?_eq_some h2))
    · intro hm hs hu
      obtain ⟨hf, ht⟩ := g.inv.1.told hm hs hu
      refine ⟨hf, ?_⟩
      rcases ht with h | ⟨r', h1, h2⟩ | ⟨h1, _⟩
      · exact .inl h
      · cases h1; exact .inr (.inr ⟨rfl, by rw [← h2, hc]⟩)
      · cases h1
  | evict e db mem hq => exact empty _ _
  | restart => exact empty _ _

theorem reach_good (env : Env) (w : World) (h : Reach env w) : Good w := by
  induction h with
  | start db => exact ⟨⟨core_empty _ _, fun _ => rfl⟩, ok_empty, fun _ => rfl⟩
  | next w w' _ n ih => exact next_good env w w' ih n

/-! ## Headlines -/

/-- No lost resolution. Between two requests, if an entry is not marked stale,
then the HTLC of each waiter is still accepted on the stored row, or in the
memory set. So once the record of an HTLC is resolved, by whatever write and
whatever its acknowledgment said, its waiters have been told, or the entry is
stale and reads the row again. [L-RES-1, S-OUT-3] -/
theorem no_lost_resolution (env : Env) (e : Entry) (db mem : Option Row)
    (h : Reach env ⟨.idle e, db, mem⟩) (hs : e.stale = false) (w : Waiter) (hw : w ∈ e.waiters) :
    ∃ r rec, (if e.memory then mem else db) = some r ∧ find r.htlcs w.key = some rec ∧
      rec.state = HtlcAccepted := by
  have g := reach_good env _ h
  have hh := g.ok.held w hw
  rw [hasHold_iff] at hh; obtain ⟨x, hx, hk⟩ := List.mem_map.1 hh
  cases hm : e.memory
  · obtain ⟨r, rec, h1, h2, h3⟩ := g.inv.1.row hm hs x hx
    exact ⟨r, rec, by simpa using h1, by rw [← hk]; exact h2, h3⟩
  · obtain ⟨r, rec, h1, h2, h3⟩ := g.inv.1.set hm x hx
    exact ⟨r, rec, by simpa using h1, by rw [← hk]; exact h2, h3⟩

/-- No lost event. Between two requests, if an entry is not stale and has seen
the row, then the last state that the clients were told is the stored one. The
row of a canceled invoice can be gone. [L-CLI-1] -/
theorem no_lost_event (env : Env) (e : Entry) (db mem : Option Row)
    (h : Reach env ⟨.idle e, db, mem⟩) (hs : e.stale = false) (hm : e.memory = false)
    (ht : e.told ≠ 0) :
    e.fresh = false ∧ ((∃ r, db = some r ∧ r.state = e.told) ∨
      (db = none ∧ e.told = InvoiceCanceled)) := by
  have g := reach_good env _ h
  obtain ⟨h1, h2⟩ := g.inv.1.told hm hs (g.inv.2 hs)
  exact ⟨h1, h2.resolve_left ht⟩

/-- A stale entry reads the row at its retry time, and any read that works makes
it agree with the row again, or removes a row that no HTLC paid. -/
theorem stale_heals (env : Env) (e : Entry) (now height : W) (hs : e.stale = true)
    (ht : now ≥ e.retryAt) :
    e.nextWake = e.retryAt ∧
    step env (.idle e) (.tick now height) = some (.loading e { op := OpRefresh }, [.load]) ∧
    ∀ row now', ∃ s effs, step env (.loading e { op := OpRefresh }) (.loaded ResultOk row now') =
      some (s, effs) ∧ s.inv.stale = false ∧ (s.isIdle = true ∨ effs = [.remove]) := by
  refine ⟨by simp [Entry.nextWake, hs], ?_, ?_⟩
  · have : e.due now height = { op := OpRefresh } := by
      unfold Entry.due; rw [hs]; simp only [ite_true]; rw [ite_eq_left (by simpa using ht)]
    simp only [step, onIdle, this]
    rw [ite_eq_right (by decide)]
    unfold begin_; rw [hs]; simp
  · intro row now'
    refine ⟨_, _, by simp only [step, onLoading]; rw [ite_eq_left (by decide)], ?_⟩
    have hd := settleDoubt_flags e row
    unfold found; dsimp only; split
    · exact ⟨hd.2, .inr rfl⟩
    · have ho : Request.own { op := OpRefresh } = true := by decide
      simp only [ho, ite_true]
      refine ⟨?_, .inl rfl⟩
      exact (publish_flags _ _ _ _).2.1.trans hd.2

end InvFsm
