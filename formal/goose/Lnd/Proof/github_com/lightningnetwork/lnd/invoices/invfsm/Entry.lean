/-
The methods of the entry in `entry.go` do what the pure ones do.
-/
module
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.invfsm.Loops
@[expose] public section
noncomputable section
namespace Perennial
open Iris Iris.BI Iris.ProgramLogic Iris.Std OFE Iris.ProofMode
namespace github_com.lightningnetwork.lnd.invoices.invfsm
section proof
variable [GooseExts] [GooseSemantics] [GooseInterp] [go_gctx : GoGlobalContext]
variable {hlc : HasLC} {GF : BundledGFunctors} [hG : HeapGS hlc GF]
variable [sem : go.Semantics] [package_sem : invfsm.Assumptions]
local notation "pkg" => pkg_id.github_com.lightningnetwork.lnd.invoices.invfsm

attribute [-instance] go.SliceSemantics.composite_literal_slice pure_wp_slice_for_range

omit package_sem in
theorem ownEntry_elim (v : Entry) (e : InvFsm.Entry) :
    ownEntry (GF := GF) v e ⊢ ∃ hs ws ps : GoSlice, ⌜v = entryGo e hs ws ps⌝ ∗
      hs ↦*□ e.holds.map holdGo ∗ ws ↦*□ e.waiters.map waiterGo ∗ ps ↦*□ e.pending.map keyGo := by
  unfold ownEntry; exact .rfl

omit package_sem in
theorem ownNew_nil {V : Type} [ZeroVal V] [TypedPointsto (GF := GF) V] :
    ⊢ ownNew (GF := GF) slice.nil ([] : List V) := by
  unfold ownNew
  ihave Hnil := ownSlice_nil (V := V) (GF := GF) DFrac.discard
  ihave Hnilcap := ownSliceCap_nil (V := V) (GF := GF)
  iframe Hnil Hnilcap

omit package_sem in
theorem ownNew_elim {V : Type} [ZeroVal V] [TypedPointsto (GF := GF) V] (sl : GoSlice)
    (vs : List V) :
    ownNew (GF := GF) sl vs ⊢ sl ↦*□ vs ∗ ownSliceCap V sl (DFrac.own 1) := by
  unfold ownNew; exact .rfl

omit package_sem in
theorem ownNew_intro {V : Type} [ZeroVal V] [TypedPointsto (GF := GF) V] (sl : GoSlice)
    (vs : List V) :
    sl ↦*□ vs ∗ ownSliceCap V sl (DFrac.own 1) ⊢ ownNew (GF := GF) sl vs := by
  unfold ownNew; exact .rfl

/-- `append(s1, s2...)` to a slice that the function built. -/
theorem wp_append_new {V : Type} [ZeroVal V] [TypedPointsto (GF := GF) V] {t : go.GoType}
    [IntoValTyped (GF := GF) V t] (s1 : GoSlice) (vs : List V) (s2 : GoSlice) (vs' : List V)
    (dq : DFrac) :
    {{ (ownNew s1 vs ∗ s2 ↦*{dq} vs' : IProp GF) }}
      (App (App (Val #(functions go.append [go.GoType.SliceType t])) (Val #s1)) (Val #s2))
    {{ (s' : GoSlice), RET #s'; ownNew s' (vs ++ vs') }} := by
  iintro %Φ ⟨Hnew, Hs2⟩ HΦ
  icases ownNew_elim _ _ $$ Hnew with ⟨#Hs1, Hcap⟩
  wp_apply wp_slice_append_persistent (V := V) (t := t) s1 vs s2 vs' dq
    $$ [Hcap Hs2] as %s' ⟨#Hs', Hcap', -⟩
  · iframe Hs1 Hcap Hs2
  iapply HΦ
  iapply ownNew_intro
  iframe Hs' Hcap'

set_option hygiene false in
/-- `append(s, v)` of one new value, where `Hnew` owns `s`. -/
macro "append_lit" : tactic => `(tactic| (
  wp_apply wp_slice_literal
  isplitr
  · ipureintro; first | rfl | trivial
  iintro %lit ⟨Hlit, -⟩
  wp_auto
  wp_apply wp_append_new _ _ _ _ (DFrac.own 1) $$ [Hnew Hlit] as %sn Hnew
  · iframe Hnew
    iexact Hlit
  try wp_auto))

set_option hygiene false in
/-- `append(sl, v)`, where `Hnew : ownNew sl vs`. It leaves `Hnew : ownNew s' (vs ++ [v])`. -/
macro "append_one " V:term:max T:term:max sl:term:max vs:term:max v:term:max : tactic =>
  `(tactic| (
  wp_apply wp_slice_literal
  isplitr
  · ipureintro; first | rfl | trivial
  iintro %lit ⟨Hlit, -⟩
  wp_auto
  icases ownNew_elim _ _ $$ Hnew with ⟨#Hs1, Hcap1⟩
  wp_apply wp_slice_append_persistent (V := $V) (t := $T) $sl $vs _ [$v] (DFrac.own 1)
    $$ [Hcap1 Hlit] as %s' ⟨#Hs2, Hcap2, -⟩
  · iframe Hs1 Hcap1; iexact Hlit
  ihave Hnew := ownNew_intro _ _ $$ [Hs2 Hcap2]
  · iframe Hs2 Hcap2
  iclear Hs1 Hs2
  try wp_auto))

theorem wp_hasHold (sl : GoSlice) (l : List InvFsm.Hold) (key : InvFsm.Key) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ sl ↦*□ l.map holdGo }}
      (App (App (Val (@! hasHold)) (Val #sl)) (Val #(keyGo key)))
    {{ RET #(InvFsm.Entry.hasHold l key); True }} := by
  wp_start as #Hs
  wp_auto
  ipersist key
  wp_apply (wp_slice_range sl (l.map holdGo) _ rfl (fun i => iprop(
    «$res0_ptr» ↦ zero_val Bool ∗ (∃ v : Hold, h_ptr ↦ v) ∗
    (True -∗ Φ #(InvFsm.Entry.hasHold l key)) ∗ ⌜InvFsm.Entry.hasHold (l.take i) key = false⌝)))
    $$ [] [«$res0» h HΦ]
  · iexact Hs
  · iframe
    ipureintro; rfl
  · imodintro
    iintro %i %v %hv ⟨Hres, ⟨%w, h⟩, HΦ, %HP⟩
    obtain ⟨x, hx, rfl⟩ : ∃ x, l[i]? = some x ∧ holdGo x = v := by simpa using hv
    have hsnoc := any_snoc (fun h => h.key == key) hx
    have hat := any_at (fun h => h.key == key) hx
    unfold InvFsm.Entry.hasHold at *
    wp_auto
    iterate 2 (all_goals (try wp_if_destruct); all_goals (try wp_auto))
    · have hk : x.key = key := keyGo_inj.1 (by simp only [keyGo, *])
      iapply forRangePostcondition_return
      wp_auto
      rw [hat (by simpa using hk)]
      iapply HΦ; ipureintro; trivial
    all_goals
      have hk : ¬ x.key = key := fun h => Hif (by rw [← h])
      iapply forRangePostcondition_do
      iframe
      ipureintro
      rw [hsnoc, HP]; simpa using hk
  · iintro ⟨Hres, ⟨%w, h⟩, HΦ, %HP⟩
    rw [List.length_map, List.take_length] at HP
    wp_auto
    rw [HP]
    iapply HΦ; ipureintro; trivial

theorem wp_hold (v : Entry) (e : InvFsm.Entry) (key : InvFsm.Key) (acc dl : w64) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownEntry v e }}
      (App (Val (v @!! Entry.ty @!! go!"hold")) (Val #(Hold.mk (keyGo key) acc dl)))
    {{ (w : Entry), RET #w; ownEntry w (e.hold ⟨key, acc, dl⟩) }} := by
  wp_start as #He
  icases ownEntry_elim _ _ $$ He with ⟨%hs, %ws, %ps, %hv, #Hh, #Hw, #Hp⟩
  subst hv
  wp_auto
  wp_apply wp_hasHold hs e.holds key $$ [$Hh]
  unfold InvFsm.Entry.hold
  dsimp only
  generalize InvFsm.Entry.hasHold e.holds key = b
  cases b
  · wp_auto
    ihave Hnil := ownSlice_nil (V := Hold) (GF := GF) DFrac.discard
    ihave Hnilcap := ownSliceCap_nil (V := Hold) (GF := GF)
    rw [show (Perennial.zero_val GoSlice) = slice.nil from rfl]
    wp_apply wp_slice_append_persistent (V := Hold) (t := Hold.ty) slice.nil [] hs
      (e.holds.map holdGo) DFrac.discard $$ [Hnil Hnilcap] as %s1 ⟨#Hs1, Hcap1, -⟩
    · iframe Hnil Hnilcap Hh
    wp_apply wp_slice_literal
    isplitr
    · ipureintro; first | rfl | trivial
    iintro %sl1 ⟨Hsl1, -⟩
    wp_auto
    wp_apply wp_slice_append_persistent (V := Hold) (t := Hold.ty) s1 _ _ [Hold.mk (keyGo key) acc dl]
      (DFrac.own 1) $$ [Hcap1 Hsl1] as %s2 ⟨#Hs2, -, -⟩
    · iframe Hs1 Hcap1; iexact Hsl1
    wp_auto
    iapply HΦ
    rw [ite_eq_right Bool.false_ne_true]
    unfold ownEntry
    iexists s2, ws, ps
    iframe Hw Hp
    isplitl []
    · ipureintro; rfl
    · simp only [List.nil_append, List.map_append, List.map_cons, List.map_nil, holdGo]
      iexact Hs2
  · wp_auto
    iapply HΦ
    rw [ite_eq_left rfl]
    iexact He

theorem wp_hasWaiter (sl : GoSlice) (l : List InvFsm.Waiter) (key : InvFsm.Key)
    (sub : w64) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ sl ↦*□ l.map waiterGo }}
      (App (App (Val (@! hasWaiter)) (Val #sl)) (Val #(Waiter.mk (keyGo key) sub)))
    {{ RET #(InvFsm.Entry.hasWaiter l ⟨key, sub⟩); True }} := by
  generalize hw : (⟨key, sub⟩ : InvFsm.Waiter) = w
  rw [show Waiter.mk (keyGo key) sub = waiterGo w by rw [← hw]; rfl]
  wp_start as #Hs
  wp_auto
  ipersist w
  wp_apply (wp_slice_range sl (l.map waiterGo) _ rfl (fun i => iprop(
    «$res0_ptr» ↦ zero_val Bool ∗ (∃ v : Waiter, have_ptr ↦ v) ∗
    (True -∗ Φ #(InvFsm.Entry.hasWaiter l w)) ∗
    ⌜InvFsm.Entry.hasWaiter (l.take i) w = false⌝))) $$ [] [«$res0» «have» HΦ]
  · iexact Hs
  · iframe
    ipureintro; rfl
  · imodintro
    iintro %i %v %hv ⟨Hres, ⟨%w0, h⟩, HΦ, %HP⟩
    obtain ⟨x, hx, rfl⟩ : ∃ x, l[i]? = some x ∧ waiterGo x = v := by simpa using hv
    have hsnoc := any_snoc (fun h => h == w) hx
    have hat := any_at (fun h => h == w) hx
    unfold InvFsm.Entry.hasWaiter at *
    wp_auto
    iterate 3 (all_goals (try wp_if_destruct); all_goals (try wp_auto))
    · have hk : x = w := by
        cases x; cases w; simp only [InvFsm.Waiter.mk.injEq]
        refine ⟨keyGo_inj.1 ?_, ?_⟩ <;> simp_all [keyGo, waiterGo]
      iapply forRangePostcondition_return
      wp_auto
      rw [hat (by simpa using hk)]
      iapply HΦ; ipureintro; trivial
    all_goals
      have hk : ¬ x = w := fun h => by subst h; simp_all
      iapply forRangePostcondition_do
      iframe
      ipureintro
      rw [hsnoc, HP]; simpa using hk
  · iintro ⟨Hres, ⟨%w0, h⟩, HΦ, %HP⟩
    rw [List.length_map, List.take_length] at HP
    wp_auto
    rw [HP]
    iapply HΦ; ipureintro; trivial

theorem wp_unsure (v : Entry) (e : InvFsm.Entry) (r : InvFsm.Request) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownEntry v e }}
      (App (Val (v @!! Entry.ty @!! go!"unsure")) (Val #(reqGo r)))
    {{ (w : Entry), RET #w; ownEntry w (e.unsure r) }} := by
  wp_start as #He
  wp_auto
  unfold InvFsm.Entry.unsure
  wp_if_destruct
  · wp_method_call
    wp_call
    wp_auto
    rw [ite_eq_right (by rw [Hif]; decide)]
    wp_apply wp_hold v e r.key 0 0 $$ [$He] as %w #Hw
    iapply HΦ
    iexact Hw
  · iapply HΦ
    rw [ite_eq_left (by simp only [bne_iff_ne]; exact Hif)]
    iexact He

theorem wp_attach (v : Entry) (e : InvFsm.Entry) (h : InvFsm.Htlc) (sub : w64) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownEntry v e }}
      (App (App (Val (v @!! Entry.ty @!! go!"attach")) (Val #(htlcGo h))) (Val #sub))
    {{ (w : Entry), RET #w; ownEntry w (e.attach h sub) }} := by
  wp_start as #He
  wp_auto
  wp_method_call
  wp_call
  wp_auto
  wp_apply wp_hold v e h.key h.acceptHeight h.deadline $$ [$He] as %w #Hw
  unfold InvFsm.Entry.attach
  generalize e.hold ⟨h.key, h.acceptHeight, h.deadline⟩ = e'
  icases ownEntry_elim _ _ $$ Hw with ⟨%hs, %ws, %ps, %hv, #Hh, #Hws, #Hp⟩
  subst hv
  wp_if_destruct
  · iapply HΦ
    rw [ite_eq_left (by simp)]
    iexact Hw
  rw [show (sub == 0) = false from beq_eq_false_iff_ne.2 Hif, Bool.false_or]
  wp_apply wp_hasWaiter ws e'.waiters h.key sub $$ [$Hws]
  generalize InvFsm.Entry.hasWaiter e'.waiters ⟨h.key, sub⟩ = b
  cases b
  · wp_auto
    ihave Hnil := ownSlice_nil (V := Waiter) (GF := GF) DFrac.discard
    ihave Hnilcap := ownSliceCap_nil (V := Waiter) (GF := GF)
    rw [show (Perennial.zero_val GoSlice) = slice.nil from rfl]
    wp_apply wp_slice_append_persistent (V := Waiter) (t := Waiter.ty) slice.nil [] ws
      (e'.waiters.map waiterGo) DFrac.discard $$ [Hnil Hnilcap] as %s1 ⟨#Hs1, Hcap1, -⟩
    · iframe Hnil Hnilcap Hws
    wp_apply wp_slice_literal
    isplitr
    · ipureintro; first | rfl | trivial
    iintro %sl1 ⟨Hsl1, -⟩
    wp_auto
    wp_apply wp_slice_append_persistent (V := Waiter) (t := Waiter.ty) s1 _ _
      [Waiter.mk (keyGo h.key) sub] (DFrac.own 1) $$ [Hcap1 Hsl1] as %s2 ⟨#Hs2, -, -⟩
    · iframe Hs1 Hcap1; iexact Hsl1
    wp_auto
    iapply HΦ
    rw [ite_eq_right Bool.false_ne_true]
    unfold ownEntry
    iexists hs, s2, ps
    iframe Hh Hp
    isplitl []
    · ipureintro; rfl
    · simp only [List.nil_append, List.map_append, List.map_cons, List.map_nil, waiterGo]
      iexact Hs2
  · wp_auto
    iapply HΦ
    rw [ite_eq_left rfl]
    iexact Hw

theorem wp_detach (v : Entry) (e : InvFsm.Entry) (sub : w64) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownEntry v e }}
      (App (Val (v @!! Entry.ty @!! go!"detach")) (Val #sub))
    {{ (w : Entry), RET #w; ownEntry w (e.detach sub) }} := by
  wp_start as #He
  icases ownEntry_elim _ _ $$ He with ⟨%hs, %ws, %ps, %hv, #Hh, #Hws, #Hp⟩
  subst hv
  wp_auto
  ihave Hnew := ownNew_nil (V := Waiter) (GF := GF)
  rw [show (Perennial.zero_val GoSlice) = slice.nil from rfl]
  wp_apply (wp_slice_range ws (e.waiters.map waiterGo) _ rfl (fun i => iprop(
    sub_ptr ↦ sub ∗ (∃ v : Waiter, w_ptr ↦ v) ∗
    (∃ sl : GoSlice, waiters_ptr ↦ sl ∗
      ownNew sl (((e.waiters.take i).filter (fun w => w.sub != sub)).map waiterGo)))))
    $$ [] [sub w waiters Hnew]
  · iexact Hws
  · iframe
    simp only [List.take_zero, List.filter_nil, List.map_nil]
    iexact Hnew
  · imodintro
    iintro %i %v %hv ⟨sub, ⟨%w0, w⟩, ⟨%sl, waiters, Hnew⟩⟩
    obtain ⟨x, hx, rfl⟩ : ∃ x, e.waiters[i]? = some x ∧ waiterGo x = v := by simpa using hv
    obtain ⟨hi, hx'⟩ := List.getElem?_eq_some_iff.1 hx
    rw [List.take_succ_eq_append_getElem hi, hx', List.filter_append, List.map_append]
    wp_auto
    by_cases hsub : x.sub = sub
    · simp only [hsub, _root_.decide_true]
      wp_auto
      iapply forRangePostcondition_do
      iframe
      rw [show List.filter (fun w => w.sub != sub) [x] = [] by simp [hsub]]
      simp only [List.map_nil, List.append_nil]
      iexact Hnew
    · simp only [hsub, _root_.decide_false, Bool.not_false]
      wp_auto
      append_one Waiter Waiter.ty sl _ (waiterGo x)
      iapply forRangePostcondition_do
      iframe
      rw [show List.filter (fun w => w.sub != sub) [x] = [x] by simp [hsub]]
      simp only [List.map_cons, List.map_nil]
      iexact Hnew
  · iintro ⟨sub, ⟨%w0, w⟩, ⟨%sl, waiters, Hnew⟩⟩
    rw [List.length_map, List.take_length]
    wp_auto
    iapply HΦ
    icases ownNew_elim _ _ $$ Hnew with ⟨#Hs1, -⟩
    unfold ownEntry InvFsm.Entry.detach
    dsimp only
    iexists hs, sl, ps
    iframe Hh Hp
    isplitl []
    · ipureintro; rfl
    · iexact Hs1
end proof
end github_com.lightningnetwork.lnd.invoices.invfsm
end Perennial
