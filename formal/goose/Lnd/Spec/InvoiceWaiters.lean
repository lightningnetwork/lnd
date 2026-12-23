module
public import Lnd.Spec.InvoiceTheorems
@[expose] public section
/-
The waiters of the held HTLCs: a step neither loses nor invents a resolution,
and what it tells them is what the row says. [S-SUB-1, S-SUB-3, L-RES-1]
-/
namespace InvFsm

/-- The waiter that an effect resolves. -/
def Effect.waiter : Effect → Option Waiter
  | .settleHtlc key sub => some ⟨key, sub⟩
  | .failHtlc key sub _ _ => some ⟨key, sub⟩
  | _ => none

/-- The waiters that a step resolves, in order. -/
def resolved (effs : List Effect) : List Waiter := effs.filterMap Effect.waiter

@[simp] theorem resolved_nil : resolved [] = [] := rfl
@[simp] theorem resolved_app (a b) : resolved (a ++ b) = resolved a ++ resolved b :=
  List.filterMap_append

/-- The shape of an entry: each HTLC is held once, each waiter waits once, and
it waits for a held HTLC. -/
structure Entry.Ok (e : Entry) : Prop where
  keys : (e.holds.map (·.key)).Nodup
  once : e.waiters.Nodup
  held : ∀ w ∈ e.waiters, Entry.hasHold e.holds w.key = true

theorem ok_empty : Entry.Ok {} := ⟨by simp, by simp, by simp⟩

theorem hasHold_iff (hs : List Hold) (k : Key) :
    Entry.hasHold hs k = true ↔ k ∈ hs.map (·.key) := by
  simp [Entry.hasHold]

/-! ## One hold -/

theorem resolved_fail (h ws why) :
    resolved (Entry.failWaiters h ws why) = Entry.waitersOf ws h.key := by
  unfold Entry.failWaiters Entry.waitersOf
  induction ws with
  | nil => rfl
  | cons w ws ih =>
    by_cases hk : (w.key == h.key) = true
    · rw [List.filter_cons_of_pos (p := fun w : Waiter => w.key == h.key) hk, List.map_cons]
      have he : w = ⟨h.key, w.sub⟩ := by rw [← beq_iff_eq.1 hk]
      unfold resolved at ih ⊢
      rw [List.filterMap_cons_some (b := w) (by simp only [Effect.waiter]; rw [← he]), ih]
    · rw [List.filter_cons_of_neg (p := fun w : Waiter => w.key == h.key) hk]; exact ih

theorem resolved_settle (h ws) :
    resolved (Entry.settleWaiters h ws) = Entry.waitersOf ws h.key := by
  have := resolved_fail h ws 0
  unfold Entry.failWaiters at this; unfold Entry.settleWaiters
  rw [← this]; simp [resolved, List.filterMap_map, Function.comp_def, Effect.waiter]

theorem hold_split (r c ws h) :
    (Entry.resolveHold r c ws h).2.1 ++ resolved (Entry.resolveHold r c ws h).2.2 =
      Entry.waitersOf ws h.key := by
  unfold Entry.resolveHold; repeat' split
  all_goals simp [resolved_fail, resolved_settle]

theorem hold_kept (r c ws h) :
    ((Entry.resolveHold r c ws h).1 = [] ∧ (Entry.resolveHold r c ws h).2.1 = []) ∨
    ∃ h', (Entry.resolveHold r c ws h).1 = [h'] ∧ h'.key = h.key := by
  unfold Entry.resolveHold; repeat' split
  all_goals simp

theorem count_waitersOf (w : Waiter) (ws : List Waiter) (k : Key) :
    (Entry.waitersOf ws k).count w = if w.key = k then ws.count w else 0 := by
  unfold Entry.waitersOf; split
  · rename_i h; exact List.count_filter (by simp [h])
  · rename_i h; rw [List.count_eq_zero]; simp [List.mem_filter, h]

/-! ## All holds -/

theorem resolve_count_aux (r c ws) (w : Waiter) : ∀ hs : List Hold,
    (hs.map (·.key)).Nodup →
    ((hs.map (Entry.resolveHold r c ws)).flatMap (·.2.1)).count w +
      (resolved ((hs.map (Entry.resolveHold r c ws)).flatMap (·.2.2))).count w =
      if w.key ∈ hs.map (·.key) then ws.count w else 0 := by
  intro hs; induction hs with
  | nil => simp
  | cons h hs ih =>
    intro hn
    simp only [List.map_cons, List.nodup_cons] at hn
    have ih := ih hn.2
    have hs1 := congrArg (List.count w) (hold_split r c ws h)
    rw [List.count_append, count_waitersOf] at hs1
    simp only [List.map_cons, List.flatMap_cons, List.count_append, resolved_app,
      List.mem_cons]
    by_cases hk : w.key = h.key
    · have : w.key ∉ hs.map (·.key) := by rw [hk]; exact hn.1
      simp only [hk, ite_true, true_or] at hs1 ⊢
      rw [← hk] at *; simp only [this, ite_false] at ih; omega
    · simp only [hk, ite_false, false_or] at hs1 ⊢; omega

theorem resolve_count (e : Entry) (r c) (ok : e.Ok) (w : Waiter) :
    (e.resolve r c).1.waiters.count w + (resolved (e.resolve r c).2).count w =
      e.waiters.count w := by
  have := resolve_count_aux r c e.waiters w e.holds ok.keys
  unfold Entry.resolve; dsimp only; rw [this]; split
  · rfl
  · rename_i h; symm; rw [List.count_eq_zero]; intro hw
    exact h ((hasHold_iff _ _).1 (ok.held w hw))

theorem resolve_keys (r c ws) : ∀ hs : List Hold,
    (((hs.map (Entry.resolveHold r c ws)).flatMap (·.1)).map (·.key)).Sublist
      (hs.map (·.key)) := by
  intro hs; induction hs with
  | nil => simp
  | cons h hs ih =>
    simp only [List.map_cons, List.flatMap_cons, List.map_append]
    rcases hold_kept r c ws h with ⟨h1, _⟩ | ⟨h', h1, hk⟩
    · rw [h1]; exact ih.trans (List.sublist_cons_self _ _)
    · rw [h1]; simp only [List.map_cons, List.map_nil, List.singleton_append, hk]
      exact ih.cons_cons _

theorem resolve_held (r c ws) (hs : List Hold) :
    ∀ w ∈ (hs.map (Entry.resolveHold r c ws)).flatMap (·.2.1),
      w.key ∈ ((hs.map (Entry.resolveHold r c ws)).flatMap (·.1)).map (·.key) := by
  intro w hw
  simp only [List.mem_flatMap, List.mem_map] at hw ⊢
  obtain ⟨_, ⟨h, hh, rfl⟩, hw⟩ := hw
  have hk : w.key = h.key := by
    have : w ∈ Entry.waitersOf ws h.key := by
      rw [← hold_split r c ws h]; exact List.mem_append_left _ hw
    simpa [Entry.waitersOf] using (List.mem_filter.1 this).2
  rcases hold_kept r c ws h with ⟨_, h2⟩ | ⟨h', h1, hk'⟩
  · rw [h2] at hw; cases hw
  · exact ⟨h', ⟨_, ⟨h, hh, rfl⟩, by rw [h1]; simp⟩, by rw [hk', hk]⟩

theorem ok_resolve (e : Entry) (r c) (ok : e.Ok) : (e.resolve r c).1.Ok where
  keys := (resolve_keys r c e.waiters e.holds).nodup ok.keys
  once := by
    rw [List.nodup_iff_count]; intro w
    have := resolve_count e r c ok w; have := List.nodup_iff_count.1 ok.once w; omega
  held := fun w hw => (hasHold_iff _ _).2 (resolve_held r c e.waiters e.holds w hw)

/-! ## Publish -/

theorem tell_same (e : Entry) (r env) :
    (e.tell r env).1.holds = e.holds ∧ (e.tell r env).1.waiters = e.waiters ∧
      resolved (e.tell r env).2 = [] := by
  unfold Entry.tell Entry.tellFresh Entry.tellState Entry.tellSets
  dsimp only
  repeat' split
  all_goals simp [resolved, Effect.waiter]

theorem copy_same (e : Entry) (r) :
    (e.copyRow r).holds = e.holds ∧ (e.copyRow r).waiters = e.waiters := by
  unfold Entry.copyRow; dsimp only; split <;> simp

theorem publish_same (e : Entry) (r c env) :
    (e.publish r c env).1.holds = (e.resolve r c).1.holds ∧
    (e.publish r c env).1.waiters = (e.resolve r c).1.waiters ∧
    resolved (e.publish r c env).2 = resolved (e.resolve r c).2 := by
  unfold Entry.publish; dsimp only
  have h1 := copy_same (e.resolve r c).1 r
  split
  · exact ⟨h1.1, h1.2, rfl⟩
  · have h2 := tell_same ((e.resolve r c).1.copyRow r) r env
    refine ⟨h2.1.trans h1.1, h2.2.1.trans h1.2, ?_⟩
    rw [resolved_app, h2.2.2, List.append_nil]

/-- An entry only counts through its holds and waiters. -/
theorem Entry.Ok.congr {a b : Entry} (ok : a.Ok) (h1 : b.holds = a.holds)
    (h2 : b.waiters = a.waiters) : b.Ok := by
  constructor
  · rw [h1]; exact ok.keys
  · rw [h2]; exact ok.once
  · rw [h1, h2]; exact ok.held

theorem ok_publish (e : Entry) (r c env) (ok : e.Ok) : (e.publish r c env).1.Ok :=
  (ok_resolve e r c ok).congr (publish_same e r c env).1 (publish_same e r c env).2.1

/-! ## Conservation -/

/-- `Keeps a effs b`: each waiter of `a` waits on in `b` or is resolved once by
the effects, and nobody else is. -/
def Keeps (a : Entry) (effs : List Effect) (b : Entry) : Prop :=
  ∀ w, b.waiters.count w + (resolved effs).count w = a.waiters.count w

/-- As `Keeps`, with one new waiter. -/
def Joins (a : Entry) (effs : List Effect) (b : Entry) (new : Waiter) : Prop :=
  ∀ w, b.waiters.count w + (resolved effs).count w = (a.waiters ++ [new]).count w

theorem keeps_publish (e : Entry) (r c env) (ok : e.Ok) :
    Keeps e (e.publish r c env).2 (e.publish r c env).1 := by
  intro w; have h := publish_same e r c env
  rw [h.2.1, h.2.2]; exact resolve_count e r c ok w

theorem gone_count_aux (ws why) (w : Waiter) : ∀ hs : List Hold,
    (hs.map (·.key)).Nodup →
    (resolved (hs.flatMap (fun h => Entry.failWaiters h ws why))).count w =
      if w.key ∈ hs.map (·.key) then ws.count w else 0 := by
  intro hs; induction hs with
  | nil => simp
  | cons h hs ih =>
    intro hn; simp only [List.map_cons, List.nodup_cons] at hn
    simp only [List.flatMap_cons, resolved_app, List.count_append, ih hn.2, resolved_fail,
      count_waitersOf, List.map_cons, List.mem_cons]
    by_cases hk : w.key = h.key
    · have : w.key ∉ hs.map (·.key) := by rw [hk]; exact hn.1
      rw [ite_eq_right this]; simp [hk]
    · simp [hk]

theorem keeps_gone (e : Entry) (ok : e.Ok) : Keeps e e.goneEffects {} := by
  intro w; unfold Entry.goneEffects
  rw [gone_count_aux _ _ _ _ ok.keys]; simp only [List.count_nil, Nat.zero_add]; split
  · rfl
  · rename_i h; symm; rw [List.count_eq_zero]; intro hw
    exact h ((hasHold_iff _ _).1 (ok.held w hw))

theorem Keeps.right {a b : Entry} {effs more} (h : Keeps a effs b) (hm : resolved more = []) :
    Keeps a (effs ++ more) b := by
  intro w; rw [resolved_app, hm, List.append_nil]; exact h w
theorem Keeps.left {a b : Entry} {effs more} (h : Keeps a effs b) (hm : resolved more = []) :
    Keeps a (more ++ effs) b := by
  intro w; rw [resolved_app, hm, List.nil_append]; exact h w
theorem Keeps.to {a b b' : Entry} {effs} (h : Keeps a effs b) (hb : b'.waiters = b.waiters) :
    Keeps a effs b' := by
  intro w; rw [hb]; exact h w
theorem Keeps.from' {a a' b : Entry} {effs} (h : Keeps a effs b) (ha : a'.waiters = a.waiters) :
    Keeps a' effs b := by
  intro w; rw [ha]; exact h w
theorem keeps_refl (e : Entry) : Keeps e [] e := fun w => by simp

theorem ok_hold (e : Entry) (h : Hold) (ok : e.Ok) : (e.hold h).Ok := by
  unfold Entry.hold; split
  · exact ok
  · rename_i hn; rw [hasHold_iff] at hn
    refine ⟨?_, ok.once, ?_⟩
    · simp only [List.map_append, List.map_cons, List.map_nil]
      rw [List.nodup_append]
      refine ⟨ok.keys, by simp, ?_⟩
      intro a ha b hb; simp only [List.mem_singleton] at hb; subst hb
      intro hab; subst hab; exact hn ha
    · intro w hw; have := ok.held w hw
      rw [hasHold_iff] at this ⊢; simp only [List.map_append]; exact List.mem_append_left _ this

theorem hold_waiters (e : Entry) (h : Hold) : (e.hold h).waiters = e.waiters := by
  unfold Entry.hold; split <;> rfl

theorem hold_has (e : Entry) (h : Hold) : Entry.hasHold (e.hold h).holds h.key = true := by
  unfold Entry.hold; split
  · assumption
  · rw [hasHold_iff]; simp

theorem ok_attach (e : Entry) (h : Htlc) (sub) (ok : e.Ok) : (e.attach h sub).Ok := by
  have ok' := ok_hold e { key := h.key, acceptHeight := h.acceptHeight, deadline := h.deadline } ok
  have hh := hold_has e { key := h.key, acceptHeight := h.acceptHeight, deadline := h.deadline }
  unfold Entry.attach; dsimp only
  revert ok' hh
  generalize e.hold { key := h.key, acceptHeight := h.acceptHeight, deadline := h.deadline } = e'
  intro ok' hh; split
  · exact ok'
  · rename_i hn
    refine ⟨ok'.keys, ?_, ?_⟩
    · rw [List.nodup_append]; refine ⟨ok'.once, by simp, ?_⟩
      intro a ha b hb; simp only [List.mem_singleton] at hb; subst hb
      intro hab; subst hab; apply hn; simp only [Bool.or_eq_true, Entry.hasWaiter,
        List.any_eq_true, beq_iff_eq]
      exact .inr ⟨_, ha, rfl⟩
    · intro w hw; rcases List.mem_append.1 hw with hw | hw
      · exact ok'.held w hw
      · simp only [List.mem_singleton] at hw; subst hw; exact hh

theorem attach_waiters (e : Entry) (h : Htlc) (sub) :
    (e.attach h sub).waiters = e.waiters ∨
      (e.attach h sub).waiters = e.waiters ++ [⟨h.key, sub⟩] := by
  unfold Entry.attach; dsimp only; split
  · exact .inl (hold_waiters _ _)
  · right; simp only [hold_waiters]

/-- What a step does to the waiters. The last case is the reply "held". -/
def Conserves (a : Entry) (req : Request) (s : Step) : Prop :=
  Keeps a s.2 s.1.inv ∨
    (.reply ReplyHeld ReasonNone ∈ s.2 ∧ Joins a s.2 s.1.inv ⟨req.key, req.sub⟩)

theorem reply_resolved (e req effs kind why) :
    resolved (reply e req effs kind why).2 = resolved effs := by
  unfold reply; split <;> simp [resolved, Effect.waiter]

theorem cons_reply {a b : Entry} {effs} (req kind why) (h : Keeps a effs b) :
    Conserves a req (reply b req effs kind why) := by
  left; intro w; rw [reply_resolved]; exact h w

/-- `OpLook` and `OpPay` come from a caller. -/
def Request.Fine (req : Request) : Prop :=
  req.op = OpLook ∨ req.op = OpPay → req.due = false

theorem cons_answer {a b : Entry} {effs} (req : Request) (h : Htlc) (hk : h.key = req.key)
    (hr : req.own = false) (hc : Keeps a effs b) : Conserves a req (answer b req effs h) := by
  unfold answer; split
  · rcases attach_waiters b h req.sub with hw | hw
    · exact cons_reply _ _ _ (hc.to hw)
    · right; constructor
      · unfold reply; simp [hr]
      · intro w; rw [reply_resolved]; simp only [reply, State.inv, hw, List.count_append, ← hk]
        have := hc w; omega
  · split <;> exact cons_reply _ _ _ hc

theorem cons_issue {a b : Entry} {effs} (req q) (hc : Keeps a effs b) :
    Conserves a q (issue b req effs) := by
  left; unfold issue; split <;> exact hc.right rfl

theorem cons_without {a b : Entry} {effs} (req) (hc : Keeps a effs b) :
    Conserves a req (without b req effs) := by
  unfold without; repeat' split
  all_goals first | exact cons_reply _ _ _ hc | exact .inl (hc.right rfl)

theorem find_key {l k h} (hf : find l k = some h) : h.key = k := by
  have := List.find?_some hf; simpa using this

theorem cons_conclude {a b : Entry} {effs} (req : Request) (fine : req.Fine) (r why)
    (hc : Keeps a effs b) : Conserves a req (conclude b req effs r why) := by
  unfold conclude; dsimp only; split
  · rename_i hop; have hop : req.op = OpPay := by simpa using hop
    split
    · rename_i h hf
      refine cons_answer req h (find_key hf) ?_ hc
      simp [Request.own, fine (.inr hop), hop, OpPay, OpTimeout, OpRefresh]
    · exact cons_reply _ _ _ hc
  · repeat' split
    all_goals exact cons_reply _ _ _ hc

theorem settleDoubt_same (e : Entry) (r) :
    (settleDoubt e r).holds = e.holds ∧ (settleDoubt e r).waiters = e.waiters := by
  unfold settleDoubt; dsimp only; split <;> simp

theorem drop_none (b) : resolved (dropEff b) = [] := by cases b <;> rfl

theorem foundRow_keeps (e : Entry) (m r env) (ok : e.Ok) :
    Keeps e (foundRow e m r env).2 (foundRow e m r env).1 ∧ (foundRow e m r env).1.Ok := by
  unfold foundRow; dsimp only
  have ok' : Entry.Ok { e with unpaid := false, cause := ReasonNone } := ok.congr rfl rfl
  exact ⟨((keeps_publish _ r _ env ok').left (drop_none m)).from' rfl, ok_publish _ _ _ _ ok'⟩

theorem cons_found (e : Entry) (req : Request) (fine : req.Fine) (r env) (ok : e.Ok) :
    Conserves e req (found e req r env) := by
  have hs := settleDoubt_same e r
  have hf := foundRow_keeps (settleDoubt e r) e.memory r env (ok.congr hs.1 hs.2)
  unfold found; dsimp only; split
  · exact .inl ((keeps_refl e).right rfl |>.to hs.2)
  revert hf; generalize foundRow (settleDoubt e r) e.memory r env = p; intro hf
  have hc : Keeps e p.2 p.1 := hf.1.from' hs.2.symm
  split
  · exact cons_reply _ _ _ hc
  split
  · rename_i hop; have hop : req.op = OpLook := by simpa using hop
    split
    · rename_i h hf'
      refine cons_answer req h (find_key hf') ?_ hc
      simp [Request.own, fine (.inl hop), hop, OpLook, OpTimeout, OpRefresh]
    · exact cons_reply _ _ _ hc
  · exact cons_issue _ _ hc

theorem cons_missing (e : Entry) (req : Request) (fine : req.Fine) (set) (ok : e.Ok) :
    Conserves e req (missing e req set) := by
  unfold missing; dsimp only; split
  · split
    · exact .inl ((keeps_gone e ok).right rfl)
    · exact cons_without _ (keeps_gone e ok)
  · have hc : Keeps e []
        { e with stale := false, fails := 0, cause := ReasonNone, fresh := false } :=
      keeps_refl e
    split
    · exact cons_reply _ _ _ hc
    split
    · exact cons_reply _ _ _ hc
    split
    · rename_i hop; have hop : req.op = OpLook := by simpa using hop
      split
      · rename_i h hf'
        refine cons_answer req h (find_key hf') ?_ hc
        simp [Request.own, fine (.inl hop), hop, OpLook, OpTimeout, OpRefresh]
      · exact cons_reply _ _ _ hc
    · exact .inl (hc.right (more := [.evaluate req]) rfl)

/-- The request that a state serves. -/
def State.req : State → Request
  | .idle _ => {}
  | .loading _ r | .evaluating _ r | .adding _ r _ | .writing _ r | .removing _ r _ _ => r

/-- A memory set is no AMP invoice, so the caller sees all of it. -/
def Event.Whole : Event → Prop
  | .evaluated row _ => row.isPartial = false
  | _ => True

/-- Nobody waits on after a set without an accepted HTLC was published. -/
theorem publish_none (e : Entry) (r c env) (hw : r.isPartial = false)
    (hn : holdsAny r.htlcs = false) : (e.publish r c env).1.waiters = [] := by
  rw [(publish_same e r c env).2.1]; unfold Entry.resolve; dsimp only
  rw [List.flatMap_eq_nil_iff]; intro p hp
  obtain ⟨h, _, rfl⟩ := List.mem_map.1 hp
  unfold Entry.resolveHold; split
  · rename_i rec hf
    have : (rec.state == HtlcAccepted) = false := by
      have hm := List.mem_of_find?_eq_some hf
      simp only [holdsAny, List.any_eq_false] at hn; simpa using hn rec hm
    simp only [this, Bool.false_eq_true, ite_false]; split <;> rfl
  · simp [hw]

theorem begin_keeps (e req) : (begin_ e req).1.inv = e ∧ resolved (begin_ e req).2 = [] := by
  unfold begin_ without issue reply; repeat' split
  all_goals simp [State.inv, resolved, Effect.waiter]

/-- The headline of this file. A step conserves the waiters: each one waits on,
or gets one resolution. Only the answer "held" adds one, and only an unsubscribe
drops them. [S-SUB-1, S-SUB-3, L-RES-1] -/
theorem step_conserves (env : Env) (s : State) (ev : Event) (r : Step) (ok : s.inv.Ok)
    (fine : s.req.Fine) (whole : ev.Whole) (hu : ∀ sub, ev ≠ .unsubscribe sub)
    (h : step env s ev = some r) : Conserves s.inv s.req r := by
  have beg : ∀ (e : Entry) q q', Conserves e q' (begin_ e q) := fun e q q' =>
    .inl (by intro w; rw [(begin_keeps e q).1, (begin_keeps e q).2]; simp)
  cases s with
  | idle e =>
    cases ev <;> simp only [step, onIdle, reduceCtorEq] at h
    · cases h; exact beg _ _ _
    · split at h <;> cases h
      · exact .inl (keeps_refl _)
      · exact beg _ _ _
    · exact absurd rfl (hu _)
  | loading e req =>
    cases ev <;> simp only [step, onLoading, reduceCtorEq] at h
    repeat' split at h
    all_goals cases h
    · exact cons_found _ _ fine _ _ ok
    · exact cons_missing _ _ fine _ ok
    · exact cons_reply _ _ _ (keeps_refl e)
  | evaluating e req =>
    cases ev <;> simp only [step, onEvaluating, reduceCtorEq] at h
    rename_i row why
    have hp : Keeps e (Entry.publish { e with memory := true } row why env).2
        (Entry.publish { e with memory := true } row why env).1 :=
      (keeps_publish { e with memory := true } row why env (ok.congr rfl rfl)).from' rfl
    repeat' split at h
    all_goals cases h
    · exact .inl ((keeps_refl e).right (more := [.addRow req]) rfl)
    · exact cons_conclude _ fine _ _ (hp.right rfl)
    · rename_i hn
      have := publish_none { e with memory := true } row why env whole (by simpa using hn)
      exact cons_conclude _ fine _ _ ((hp.to this.symm).right (drop_none _))
  | adding e req w =>
    cases ev <;> simp only [step, onAdding, reduceCtorEq] at h
    rename_i res row now
    split at h
    · cases h; exact cons_issue _ _ (keeps_refl e)
    split at h
    · cases h
      exact cons_conclude _ fine _ _ (((keeps_publish
        { e with memory := false, fresh := true } row w env (ok.congr rfl rfl)).from' rfl).left
        (drop_none _))
    split at h
    · have : Keeps e (if e.memory then e.goneEffects ++ [.dropSet] else [])
          (if e.memory then {} else e) := by
        split
        · exact (keeps_gone e ok).right rfl
        · exact keeps_refl e
      split at h <;> cases h <;> exact cons_reply _ _ _ this
    · cases h; refine cons_reply _ _ _ ((keeps_refl e).to ?_)
      simp only [Entry.failed]; split <;> rfl
  | writing e req =>
    cases ev <;> simp only [step, onWriting, reduceCtorEq] at h
    rename_i res row done now
    have rem : ∀ k w, Conserves e req (.removing e req k w, [.remove]) := fun k w =>
      .inl ((keeps_refl e).right (more := [.remove]) rfl)
    split at h
    · split at h
      · cases h; exact rem _ _
      · cases h
        refine cons_conclude _ fine _ _ (((keeps_publish { e with unpaid := false } row done.why
          env (ok.congr rfl rfl)).from' rfl).to ?_)
        split <;> rfl
    split at h
    · split at h <;> cases h <;> exact rem _ _
    · have : ∀ b : Bool, (if b then ({ e with cause := done.why }.unsure req).failed now env
          else e).waiters = e.waiters := by
        intro b; cases b
        · rfl
        · simp only [ite_true, Entry.failed, Entry.unsure]; split
          · rfl
          · simp [hold_waiters]
      split at h <;> cases h
      · exact cons_without _ ((keeps_refl e).to (this _))
      · exact cons_reply _ _ _ ((keeps_refl e).to (this _))
  | removing e req k w =>
    cases ev <;> simp only [step, onRemoving, reduceCtorEq] at h
    repeat' split at h
    all_goals cases h
    · exact cons_reply _ _ _ (keeps_refl e)
    · exact cons_reply _ _ _ (keeps_gone e ok)
    · exact cons_without _ (keeps_gone e ok)

/-! ## The shape is kept -/

theorem ok_reply (e : Entry) (req effs kind why) (ok : e.Ok) :
    (reply e req effs kind why).1.inv.Ok := ok

theorem ok_answer (e : Entry) (req effs h) (ok : e.Ok) : (answer e req effs h).1.inv.Ok := by
  unfold answer; repeat' split
  · exact ok_attach _ _ _ ok
  · exact ok
  · exact ok

theorem ok_issue (e : Entry) (req effs) (ok : e.Ok) : (issue e req effs).1.inv.Ok := by
  unfold issue; split <;> exact ok

theorem ok_without (e : Entry) (req effs) (ok : e.Ok) : (without e req effs).1.inv.Ok := by
  unfold without; repeat' split
  all_goals exact ok

theorem ok_conclude (e : Entry) (req effs r why) (ok : e.Ok) :
    (conclude e req effs r why).1.inv.Ok := by
  unfold conclude; dsimp only; repeat' split
  all_goals first | exact ok_answer _ _ _ _ ok | exact ok

theorem ok_found (e : Entry) (req r env) (ok : e.Ok) : (found e req r env).1.inv.Ok := by
  have hs := settleDoubt_same e r
  have ok' : (settleDoubt e r).Ok := ok.congr hs.1 hs.2
  have hf := (foundRow_keeps (settleDoubt e r) e.memory r env ok').2
  unfold found; dsimp only; split
  · exact ok'
  revert hf; generalize foundRow (settleDoubt e r) e.memory r env = p; intro hf
  repeat' split
  all_goals first | exact hf | exact ok_answer _ _ _ _ hf | exact ok_issue _ _ _ hf

theorem ok_missing (e : Entry) (req set) (ok : e.Ok) : (missing e req set).1.inv.Ok := by
  have ok' : Entry.Ok { e with stale := false, fails := 0, cause := ReasonNone, fresh := false } :=
    ok.congr rfl rfl
  unfold missing; dsimp only; repeat' split
  all_goals first
    | exact ok_empty | exact ok_without _ _ _ ok_empty | exact ok' | exact ok_answer _ _ _ _ ok'

theorem ok_detach (e : Entry) (sub) (ok : e.Ok) : (e.detach sub).Ok where
  keys := ok.keys
  once := ok.once.sublist List.filter_sublist
  held := fun w hw => ok.held w (List.mem_filter.1 hw).1

/-- Every step keeps the shape of the entry. -/
theorem step_ok (env : Env) (s : State) (ev : Event) (r : Step) (ok : s.inv.Ok)
    (h : step env s ev = some r) : r.1.inv.Ok := by
  have beg : ∀ (e : Entry) q, e.Ok → (begin_ e q).1.inv.Ok := fun e q ok => by
    rw [(begin_keeps e q).1]; exact ok
  cases s with
  | idle e =>
    cases ev <;> simp only [step, onIdle, reduceCtorEq] at h
    · cases h; exact beg _ _ ok
    · split at h <;> cases h
      · exact ok
      · exact beg _ _ ok
    · cases h; exact ok_detach _ _ ok
  | loading e req =>
    cases ev <;> simp only [step, onLoading, reduceCtorEq] at h
    repeat' split at h
    all_goals cases h
    · exact ok_found _ _ _ _ ok
    · exact ok_missing _ _ _ ok
    · exact Entry.Ok.congr ok rfl rfl
  | evaluating e req =>
    cases ev <;> simp only [step, onEvaluating, reduceCtorEq] at h
    rename_i row why
    repeat' split at h
    all_goals cases h
    · exact ok
    · exact ok_conclude _ _ _ _ _ (ok_publish _ _ _ _ (ok.congr rfl rfl))
    · exact ok_conclude _ _ _ _ _ ok_empty
  | adding e req w =>
    cases ev <;> simp only [step, onAdding, reduceCtorEq] at h
    rename_i res row now
    split at h
    · cases h; exact ok_issue _ _ _ (ok.congr rfl rfl)
    split at h
    · cases h; exact ok_conclude _ _ _ _ _ (ok_publish _ _ _ _ (ok.congr rfl rfl))
    split at h
    · have : Entry.Ok (if e.memory then {} else e) := by
        split
        · exact ok_empty
        · exact ok
      split at h <;> cases h <;> exact this
    · cases h; refine Entry.Ok.congr ok ?_ ?_ <;>
        simp only [reply, State.inv, Entry.failed] <;> split <;> rfl
  | writing e req =>
    cases ev <;> simp only [step, onWriting, reduceCtorEq] at h
    rename_i res row done now
    split at h
    · split at h
      · cases h; exact ok
      · cases h; refine ok_conclude _ _ _ _ _ ?_
        have := ok_publish { e with unpaid := false } row done.why env (ok.congr rfl rfl)
        split
        · exact this.congr rfl rfl
        · exact this
    split at h
    · split at h <;> cases h <;> exact ok
    · have : ∀ b : Bool, Entry.Ok (if b then ({ e with cause := done.why }.unsure req).failed now
          env else e) := by
        intro b; cases b
        · exact ok
        · have ok' : Entry.Ok { e with cause := done.why } := ok.congr rfl rfl
          simp only [ite_true]
          refine Entry.Ok.congr (a := Entry.unsure { e with cause := done.why } req) ?_ rfl rfl
          unfold Entry.unsure; split
          · exact ok'
          · exact ok_hold _ _ ok'
      split at h <;> cases h
      · exact ok_without _ _ _ (this _)
      · exact this _
  | removing e req k w =>
    cases ev <;> simp only [step, onRemoving, reduceCtorEq] at h
    repeat' split at h
    all_goals cases h
    · exact Entry.Ok.congr ok rfl rfl
    · exact ok_empty
    · exact ok_without _ _ _ ok_empty

/-! ## What the waiters are told is what the row says -/

/-- The row that an event brings, if the state reads it as the current one. -/
def Event.row? : Event → Option Row
  | .loaded res row _ => if res == ResultOk then some row else none
  | .evaluated row _ => some row
  | .added res row _ => if res == ResultOk then some row else none
  | .wrote res row _ _ => if res == ResultOk then some row else none
  | _ => none

/-- An effect on a waiter, or a reply that settles, agrees with the row. A fail
without a row comes from an invoice that is gone. -/
def Effect.Honest (row : Option Row) : Effect → Prop
  | .settleHtlc key _ =>
      ∃ r rec, row = some r ∧ find r.htlcs key = some rec ∧ releasedState rec.state = true
  | .failHtlc key _ _ _ =>
      ∀ r rec, row = some r → find r.htlcs key = some rec →
        rec.state ≠ HtlcAccepted ∧ releasedState rec.state = false
  | _ => True

def Truths (row : Option Row) (effs : List Effect) : Prop := ∀ x ∈ effs, x.Honest row

theorem Truths.app {row a b} (ha : Truths row a) (hb : Truths row b) : Truths row (a ++ b) := by
  intro x hx; rcases List.mem_append.1 hx with h | h
  · exact ha x h
  · exact hb x h

/-- An effect that resolves no waiter says nothing about the row. -/
theorem truths_quiet {row effs} (h : resolved effs = []) : Truths row effs := by
  intro x hx
  have : x.waiter = none := by
    unfold resolved at h; rw [List.filterMap_eq_nil_iff] at h; exact h x hx
  cases x <;> first | trivial | simp [Effect.waiter] at this

theorem truths_resolve (e : Entry) (r c) : Truths (some r) (e.resolve r c).2 := by
  intro x hx
  simp only [Entry.resolve, List.mem_flatMap, List.mem_map] at hx
  obtain ⟨_, ⟨h, _, rfl⟩, hx⟩ := hx
  unfold Entry.resolveHold at hx
  have fails : ∀ why, x ∈ Entry.failWaiters h e.waiters why →
      (∀ rec, find r.htlcs h.key = some rec →
        rec.state ≠ HtlcAccepted ∧ releasedState rec.state = false) → x.Honest (some r) := by
    intro why hx hr; simp only [Entry.failWaiters, List.mem_map] at hx
    obtain ⟨_, _, rfl⟩ := hx; intro r' rec h1 h2; cases h1; exact hr rec h2
  split at hx
  · rename_i rec hf
    split at hx
    · cases hx
    split at hx
    · rename_i hs; simp only [Entry.settleWaiters, List.mem_map] at hx
      obtain ⟨_, _, rfl⟩ := hx; exact ⟨r, rec, rfl, hf, hs⟩
    · rename_i h1 h2
      refine fails _ hx ?_; intro rec' h'; rw [hf] at h'; cases h'
      exact ⟨by simpa using h1, by simpa using h2⟩
  · rename_i hf; split at hx
    · cases hx
    · refine fails _ hx ?_; intro rec' h'; rw [hf] at h'; cases h'

theorem truths_publish (e : Entry) (r c env) : Truths (some r) (e.publish r c env).2 := by
  unfold Entry.publish; dsimp only; split
  · exact truths_resolve _ _ _
  · exact (truths_resolve _ _ _).app (truths_quiet (tell_same _ _ _).2.2)

theorem truths_gone (e : Entry) : Truths none e.goneEffects := by
  intro x hx; simp only [Entry.goneEffects, Entry.failWaiters, List.mem_flatMap, List.mem_map] at hx
  obtain ⟨_, _, _, _, rfl⟩ := hx; intro _ _ h; cases h

theorem truths_foundRow (e : Entry) (m r env) : Truths (some r) (foundRow e m r env).2 :=
  (truths_quiet (drop_none m)).app (truths_publish _ _ _ _)

/-- Every function that ends a step only appends effects that say nothing. -/
theorem truths_tail {row effs} (s : Step) (h : Truths row effs)
    (ht : ∃ more, s.2 = effs ++ more ∧ resolved more = []) : Truths row s.2 := by
  obtain ⟨more, h1, h2⟩ := ht; rw [h1]; exact h.app (truths_quiet h2)

theorem tail_reply (e req effs kind why) :
    ∃ more, (reply e req effs kind why).2 = effs ++ more ∧ resolved more = [] := by
  unfold reply; split
  · exact ⟨_, rfl, rfl⟩
  · exact ⟨[], by simp, rfl⟩
theorem tail_answer (e req effs h) :
    ∃ more, (answer e req effs h).2 = effs ++ more ∧ resolved more = [] := by
  unfold answer; repeat' split
  all_goals exact tail_reply _ _ _ _ _
theorem tail_issue (e req effs) :
    ∃ more, (issue e req effs).2 = effs ++ more ∧ resolved more = [] := by
  unfold issue; split <;> exact ⟨_, rfl, rfl⟩
theorem tail_without (e req effs) :
    ∃ more, (without e req effs).2 = effs ++ more ∧ resolved more = [] := by
  unfold without; repeat' split
  all_goals first | exact ⟨_, rfl, rfl⟩ | exact tail_reply _ _ _ _ _
theorem tail_conclude (e req effs r why) :
    ∃ more, (conclude e req effs r why).2 = effs ++ more ∧ resolved more = [] := by
  unfold conclude; dsimp only; repeat' split
  all_goals first | exact tail_answer _ _ _ _ | exact tail_reply _ _ _ _ _

/-- A waiter is told "settle" only if the stored record is released, and "fail"
only if it is neither held nor released. [S-PRE-1, S-OUT-2, S-OUT-3] -/
theorem step_true (env : Env) (s : State) (ev : Event) (r : Step)
    (h : step env s ev = some r) : Truths ev.row? r.2 := by
  have nil : ∀ row, Truths row [] := fun row x hx => by cases hx
  cases s with
  | idle e =>
    cases ev <;> simp only [step, onIdle, reduceCtorEq] at h
    · cases h; exact truths_quiet (begin_keeps _ _).2
    · split at h <;> cases h
      · exact nil _
      · exact truths_quiet (begin_keeps _ _).2
    · cases h; exact nil _
  | loading e req =>
    cases ev <;> simp only [step, onLoading, reduceCtorEq] at h
    rename_i res row now
    repeat' split at h
    all_goals cases h
    · rename_i hr; simp only [Event.row?, hr, ite_true]
      unfold found; dsimp only; split
      · exact truths_quiet rfl
      have hf := truths_foundRow (settleDoubt e row) e.memory row env
      revert hf; generalize foundRow (settleDoubt e row) e.memory row env = p; intro hf
      repeat' split
      all_goals first
        | exact truths_tail _ hf (tail_reply _ _ _ _ _)
        | exact truths_tail _ hf (tail_answer _ _ _ _)
        | exact truths_tail _ hf (tail_issue _ _ _)
    · rename_i hr _; simp only [Event.row?, hr, Bool.false_eq_true, ite_false]
      unfold missing; dsimp only; repeat' split
      all_goals first
        | exact truths_tail (.evaluating {} req, _) (truths_gone e) ⟨_, rfl, rfl⟩
        | exact truths_tail _ (truths_gone e) (tail_without _ _ _)
        | exact truths_tail _ (nil _) (tail_reply _ _ _ _ _)
        | exact truths_tail _ (nil _) (tail_answer _ _ _ _)
        | exact truths_quiet rfl
    · exact truths_tail _ (nil _) (tail_reply _ _ _ _ _)
  | evaluating e req =>
    cases ev <;> simp only [step, onEvaluating, reduceCtorEq] at h
    repeat' split at h
    all_goals cases h
    · exact truths_quiet rfl
    · exact truths_tail _ ((truths_publish _ _ _ _).app (truths_quiet rfl))
        (tail_conclude _ _ _ _ _)
    · exact truths_tail _ ((truths_publish _ _ _ _).app (truths_quiet (drop_none _)))
        (tail_conclude _ _ _ _ _)
  | adding e req w =>
    cases ev <;> simp only [step, onAdding, reduceCtorEq] at h
    rename_i res row now
    split at h
    · cases h; exact truths_tail _ (nil _) (tail_issue _ _ _)
    split at h
    · rename_i hr; cases h; simp only [Event.row?, hr, ite_true]
      exact truths_tail _ ((truths_quiet (drop_none _)).app (truths_publish _ _ _ _))
        (tail_conclude _ _ _ _ _)
    rename_i hr
    have hg : Truths (Event.added res row now).row?
        (if e.memory then e.goneEffects ++ [.dropSet] else []) := by
      simp only [Event.row?, hr, Bool.false_eq_true, ite_false]; split
      · exact (truths_gone e).app (truths_quiet rfl)
      · exact nil _
    split at h
    · split at h <;> cases h <;> exact truths_tail _ hg (tail_reply _ _ _ _ _)
    · cases h; exact truths_tail _ (nil _) (tail_reply _ _ _ _ _)
  | writing e req =>
    cases ev <;> simp only [step, onWriting, reduceCtorEq] at h
    split at h
    · rename_i hr; split at h <;> cases h
      · exact truths_quiet rfl
      · simp only [Event.row?, hr, ite_true]
        exact truths_tail _ (truths_publish _ _ _ _) (tail_conclude _ _ _ _ _)
    · repeat' split at h
      all_goals cases h
      all_goals first
        | exact truths_quiet rfl
        | exact truths_tail _ (nil _) (tail_without _ _ _)
        | exact truths_tail _ (nil _) (tail_reply _ _ _ _ _)
  | removing e req k w =>
    cases ev <;> simp only [step, onRemoving, reduceCtorEq] at h
    repeat' split at h
    all_goals cases h
    · exact truths_tail _ (nil _) (tail_reply _ _ _ _ _)
    · exact truths_tail _ (truths_gone e) (tail_reply _ _ _ _ _)
    · exact truths_tail _ (truths_gone e) (tail_without _ _ _)

end InvFsm
