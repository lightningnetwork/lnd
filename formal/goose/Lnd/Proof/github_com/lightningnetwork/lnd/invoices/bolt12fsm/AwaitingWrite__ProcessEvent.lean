module
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.bolt12fsm.Specs
@[expose] public section
noncomputable section
namespace Perennial
open Iris Iris.BI Iris.ProgramLogic Iris.Std OFE Iris.ProofMode
namespace github_com.lightningnetwork.lnd.invoices.bolt12fsm
section proof
variable [GooseExts] [GooseSemantics] [GooseInterp] [go_gctx : GoGlobalContext]
variable {hlc : HasLC} {GF : BundledGFunctors} [hG : HeapGS hlc GF]
variable [sem : go.Semantics] [package_sem : bolt12fsm.Assumptions]

-- as in Perennial's slices.AppendSeq: keep slice literals folded for `wp_slice_literal`
attribute [-instance] go.SliceSemantics.composite_literal_slice

theorem step_writeOK (set : Bolt12Fsm.HSet) (req : Bolt12Fsm.Request) (next : List Bolt12Fsm.Htlc)
    (c : Contract) (verd : Bolt12Fsm.Verdict) :
    Bolt12Fsm.step (.awaitingWrite set req next c verd) (.written (W64 0)) =
      .ok .noSet ((if set.held then [.deleteSet] else []) ++ [.notifyOpen]
        ++ Bolt12Fsm.writtenOutcome req next c verd) := by
  have h : Bolt12Fsm.WriteOK = W64 0 := by unfold Bolt12Fsm.WriteOK; rfl
  simp only [Bolt12Fsm.step, ← h, beq_self_eq_true, ite_true]

theorem step_writeDup (set : Bolt12Fsm.HSet) (req : Bolt12Fsm.Request) (next : List Bolt12Fsm.Htlc)
    (c : Contract) (verd : Bolt12Fsm.Verdict) :
    Bolt12Fsm.step (.awaitingWrite set req next c verd) (.written (W64 1)) =
      .ok (Bolt12Fsm.dropSet set).1 ((Bolt12Fsm.dropSet set).2 ++ Bolt12Fsm.foreignOutcome req) := by
  have h0 : Bolt12Fsm.WriteOK = W64 0 := by unfold Bolt12Fsm.WriteOK; rfl
  have h1 : Bolt12Fsm.WriteDuplicate = W64 1 := by unfold Bolt12Fsm.WriteDuplicate; rfl
  simp only [Bolt12Fsm.step, h0, h1]
  rfl

theorem step_writeOther (set : Bolt12Fsm.HSet) (req : Bolt12Fsm.Request) (next : List Bolt12Fsm.Htlc)
    (c : Contract) (verd : Bolt12Fsm.Verdict) (w : w64) (h0 : w ≠ W64 0) (h1 : w ≠ W64 1) :
    Bolt12Fsm.step (.awaitingWrite set req next c verd) (.written w) =
      .ok (Bolt12Fsm.idle set) [.returnError req.key Bolt12Fsm.CauseStore] := by
  have e0 : Bolt12Fsm.WriteOK = W64 0 := by unfold Bolt12Fsm.WriteOK; rfl
  have e1 : Bolt12Fsm.WriteDuplicate = W64 1 := by unfold Bolt12Fsm.WriteDuplicate; rfl
  simp only [Bolt12Fsm.step, e0, e1, beq_iff_eq]
  rw [if_neg (by exact h0), if_neg (by exact h1)]

theorem step_aw_other (set : Bolt12Fsm.HSet) (req : Bolt12Fsm.Request) (next : List Bolt12Fsm.Htlc)
    (c : Contract) (verd : Bolt12Fsm.Verdict) (e : Bolt12Fsm.Event) (h : ∀ w, e ≠ .written w) :
    Bolt12Fsm.step (.awaitingWrite set req next c verd) e =
      Bolt12Fsm.processWaiting (.awaitingWrite set req next c verd) e := by
  cases e <;> first | (exfalso; exact h _ rfl) | simp only [Bolt12Fsm.step]

set_option hygiene false in
/-- A non-`Written` event: the type assertion fails and the method calls
`processWaiting`, whose spec is a hypothesis. -/
local macro "pw_case " ev:term : tactic => `(tactic| (
    simp only [ownEvent]
    icases He with %Hev
    subst Hev
    wp_auto
    wp_apply wp_processWaiting _ _ (.awaitingWrite set req next c verd) $ev trivial
        $$ [Hset Hnext] as %t %err Hr
    · isplitl [Hset Hnext]
      · simp only [ownState]
        iexists l, ⟨held, hts⟩, nsl
        iframe Hl Hset Hnext
        ipureintro; first | rfl | trivial
      · simp only [ownEvent]; ipureintro; first | rfl | trivial
    iapply HΦ
    rw [step_aw_other set req next c verd _ (by intro w h; cases h)]
    iexact Hr))

theorem AwaitingWrite.ProcessEvent.wp_proof
    (wp_processWaiting : processWaiting.spec (GF := GF) (hG := hG))
    (wp_to : to.spec (GF := GF) (hG := hG))
    (wp_idle : idle.spec (GF := GF) (hG := hG))
    (wp_dropSet : dropSet.spec (GF := GF) (hG := hG))
    (wp_foreignOutcome : foreignOutcome.spec (GF := GF) (hG := hG))
    (wp_writtenOutcome : writtenOutcome.spec (GF := GF) (hG := hG)) :
    AwaitingWrite.ProcessEvent.spec (GF := GF) (hG := hG) :=
  fun l set req next c verd ev e env => by
  wp_start as ⟨Hs, He⟩
  icases Hs with ⟨%sv, %nsl, #Hl, Hset, Hnext⟩
  rcases sv with ⟨held, hts⟩
  cases e with
  | written w =>
    simp only [ownEvent]
    icases He with %Hev
    subst Hev
    iStructNamed Hl
    simp only [ownSet]
    icases Hset with ⟨%Hheld, Hhtlcs⟩
    iStructNamed HtlcSet
    wp_auto
    wp_if_destruct
    · -- WriteOK
      ihave Hnil := ownSlice_nil (V := GoInterface) (GF := GF) DFrac.discard
      ihave Hnilcap := ownSliceCap_nil (V := GoInterface) (GF := GF)
      wp_if_destruct
      · -- not held: NotifyOpen first
        wp_apply wp_slice_literal
        isplitr
        · ipureintro; first | rfl | trivial
        iintro %sl1 ⟨Hsl1, -⟩
        wp_auto
        rw [show (Perennial.zero_val GoSlice) = slice.nil from rfl]
        wp_apply wp_slice_append_persistent (V := GoInterface) (t := Effect.ty) slice.nil [] _ [interface.mkOk NotifyOpen.ty #(Perennial.zero_val NotifyOpen)] (DFrac.own 1) $$ [Hnil Hnilcap Hsl1] as %s1 ⟨#Hs1, Hcap1, -⟩
        · iframe Hnil Hnilcap
          iexact Hsl1
        wp_apply wp_writtenOutcome req nsl next c verd $$ [$Hnext] as %s2 Hw
        unfold ownEffects
        icases Hw with ⟨%vs2, #Hs2, Hb2⟩
        wp_apply wp_slice_append_persistent (V := GoInterface) (t := Effect.ty) s1 _ s2 vs2 DFrac.discard $$ [Hs1 Hcap1 Hs2] as %s3 ⟨#Hs3, Hcap3, -⟩
        · iframe Hs1 Hcap1 Hs2
        wp_alloc ns as Hns
        ipersist Hns
        wp_auto
        wp_apply wp_to (interface.mkOk NoSet.ty.PointerType #ns) .noSet s3
            ([.notifyOpen] ++ Bolt12Fsm.writtenOutcome req next c verd) $$ [Hb2] as %t Ht
        · isplitl []
          · unfold ownState; iexists ns; iframe Hns; ipureintro; rfl
          · unfold ownEffects
            iexists _
            isplitl []
            · iexact Hs3
            simp only [List.nil_append, List.singleton_append]
            iapply (BigSepL2.bigSepL2_cons).2
            isplitl []
            · simp only [ownEffect]; ipureintro; first | rfl | trivial
            iexact Hb2
        iapply HΦ
        rw [step_writeOK, ← Hheld]
        simp only [ownResult, Bool.false_eq_true, ite_false, List.nil_append]
        isplitl []
        · ipureintro; first | rfl | trivial
        iexact Ht
      · -- held: DeleteSet, then NotifyOpen
        wp_apply wp_slice_literal
        isplitr
        · ipureintro; first | rfl | trivial
        iintro %sl0 ⟨Hsl0, -⟩
        wp_auto
        rw [show (Perennial.zero_val GoSlice) = slice.nil from rfl]
        wp_apply wp_slice_append_persistent (V := GoInterface) (t := Effect.ty) slice.nil [] _ [interface.mkOk DeleteSet.ty #(Perennial.zero_val DeleteSet)] (DFrac.own 1) $$ [Hnil Hnilcap Hsl0] as %s0 ⟨#Hs0, Hcap0, -⟩
        · iframe Hnil Hnilcap
          iexact Hsl0
        wp_apply wp_slice_literal
        isplitr
        · ipureintro; first | rfl | trivial
        iintro %sl1 ⟨Hsl1, -⟩
        wp_auto
        wp_apply wp_slice_append_persistent (V := GoInterface) (t := Effect.ty) s0 _ _ [interface.mkOk NotifyOpen.ty #(Perennial.zero_val NotifyOpen)] (DFrac.own 1) $$ [Hs0 Hcap0 Hsl1] as %s1 ⟨#Hs1, Hcap1, -⟩
        · iframe Hs0 Hcap0
          iexact Hsl1
        wp_auto
        wp_apply wp_writtenOutcome req nsl next c verd $$ [$Hnext] as %s2 Hw
        unfold ownEffects
        icases Hw with ⟨%vs2, #Hs2, Hb2⟩
        wp_apply wp_slice_append_persistent (V := GoInterface) (t := Effect.ty) s1 _ s2 vs2 DFrac.discard $$ [Hs1 Hcap1 Hs2] as %s3 ⟨#Hs3, Hcap3, -⟩
        · iframe Hs1 Hcap1 Hs2
        wp_alloc ns as Hns
        ipersist Hns
        wp_auto
        wp_apply wp_to (interface.mkOk NoSet.ty.PointerType #ns) .noSet s3
            ([.deleteSet, .notifyOpen] ++ Bolt12Fsm.writtenOutcome req next c verd) $$ [Hb2] as %t Ht
        · isplitl []
          · unfold ownState; iexists ns; iframe Hns; ipureintro; rfl
          · unfold ownEffects
            iexists _
            isplitl []
            · iexact Hs3
            simp only [List.nil_append, List.singleton_append, List.cons_append]
            iapply (BigSepL2.bigSepL2_cons).2
            isplitl []
            · simp only [ownEffect]; ipureintro; first | rfl | trivial
            iapply (BigSepL2.bigSepL2_cons).2
            isplitl []
            · simp only [ownEffect]; ipureintro; first | rfl | trivial
            iexact Hb2
        iapply HΦ
        rw [step_writeOK, ← Hheld]
        simp only [ownResult, ite_true, List.cons_append, List.nil_append, List.singleton_append]
        isplitl []
        · ipureintro; first | rfl | trivial
        iexact Ht
    · wp_if_destruct
      · -- WriteDuplicate
        wp_apply wp_dropSet ⟨held, hts⟩ set $$ [Hhtlcs] as %nv %dsl ⟨Hst, Hd⟩
        · simp only [ownSet]; isplitl []
          · ipureintro; exact Hheld
          iexact Hhtlcs
        unfold ownEffectsCap ownEffects
        icases Hd with ⟨⟨%vs1, #Hs1, Hb1⟩, Hcap1⟩
        wp_apply wp_foreignOutcome req as %s2 Hw
        unfold ownEffects
        icases Hw with ⟨%vs2, #Hs2, Hb2⟩
        wp_apply wp_slice_append_persistent (V := GoInterface) (t := Effect.ty) dsl _ s2 vs2 DFrac.discard $$ [Hs1 Hcap1 Hs2] as %s3 ⟨#Hs3, Hcap3, -⟩
        · iframe Hs1 Hcap1 Hs2
        wp_auto
        wp_apply wp_to nv (Bolt12Fsm.dropSet set).1 s3
            ((Bolt12Fsm.dropSet set).2 ++ Bolt12Fsm.foreignOutcome req) $$ [Hst Hb1 Hb2] as %t Ht
        · iframe Hst
          unfold ownEffects
          iexists _
          isplitl []
          · iexact Hs3
          iapply (BigSepL2.bigSepL2_app_wand) $$ Hb1 Hb2
        iapply HΦ
        rw [step_writeDup]
        simp only [ownResult]
        isplitl []
        · ipureintro; first | rfl | trivial
        iexact Ht
      · -- default: store fault
        wp_apply wp_idle ⟨held, hts⟩ set $$ [Hhtlcs] as %nv Hst
        · simp only [ownSet]; isplitl []
          · ipureintro; exact Hheld
          iexact Hhtlcs
        wp_apply wp_slice_literal
        isplitr
        · ipureintro; first | rfl | trivial
        iintro %sl1 ⟨Hsl1, -⟩
        ipersist Hsl1
        wp_auto
        wp_apply wp_to nv (Bolt12Fsm.idle set) _ [.returnError req.key Bolt12Fsm.CauseStore] $$ [Hst] as %t Ht
        · iframe Hst
          unfold ownEffects
          iexists _
          isplitl []
          · iexact Hsl1
          iapply (BigSepL2.bigSepL2_cons).2
          isplitl []
          · simp only [ownEffect]; ipureintro
            have h : Bolt12Fsm.CauseStore = W64 1 := by unfold Bolt12Fsm.CauseStore; rfl
            rw [h]
          iapply (BigSepL2.bigSepL2_nil).2; ipureintro; trivial
        iapply HΦ
        rw [step_writeOther set req next c verd w (by assumption) (by assumption)]
        simp only [ownResult]
        isplitl []
        · ipureintro; first | rfl | trivial
        iexact Ht
  | nil => pw_case .nil
  | htlcArrived k m r sp => pw_case (.htlcArrived k m r sp)
  | htlcUpdate k r => pw_case (.htlcUpdate k r)
  | timerFired k => pw_case (.timerFired k)
  | cancelRequested => pw_case .cancelRequested
  | spontaneousInvoice k => pw_case (.spontaneousInvoice k)
  | addInvoice => pw_case .addInvoice
  | foreignRowFound k => pw_case (.foreignRowFound k)
  | restart => pw_case .restart
  | rowLookedUp lk o ct => pw_case (.rowLookedUp lk o ct)
  | rebuilt ok => pw_case (.rebuilt ok)
  | evaluated er ct hs vd =>
    simp only [ownEvent]
    icases He with ⟨%esl, %Hev, Hev_h⟩
    subst Hev
    wp_auto
    wp_apply wp_processWaiting _ _ (.awaitingWrite set req next c verd) (.evaluated er ct hs vd) trivial
        $$ [Hset Hnext Hev_h] as %t %err Hr
    · isplitl [Hset Hnext]
      · simp only [ownState]
        iexists l, ⟨held, hts⟩, nsl
        iframe Hl Hset Hnext
        ipureintro; first | rfl | trivial
      · simp only [ownEvent]
        iexists esl
        iframe Hev_h
        ipureintro; first | rfl | trivial
    iapply HΦ
    rw [step_aw_other set req next c verd _ (by intro w h; cases h)]
    iexact Hr
end proof
end github_com.lightningnetwork.lnd.invoices.bolt12fsm
end Perennial
