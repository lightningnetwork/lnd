/-
The rule for `for i, x := range xs` over a slice that nobody writes to.
Perennial has it for strings (`wp_string_for_range`); for slices it only
unfolds the loop.
-/
module
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.invfsm.Rep
@[expose] public section
noncomputable section
namespace Perennial
open Iris Iris.BI Iris.ProgramLogic Iris.Std
section proof
variable [GooseExts] [GooseSemantics] [GooseInterp] [go_gctx : GoGlobalContext]
variable {hlc : HasLC} {GF : BundledGFunctors} [hG : HeapGS hlc GF]
variable [sem : go.Semantics]
variable {V : Type} [ZeroVal V] [TypedPointsto (GF := GF) V]

/-- `P i` is the invariant before the `i`-th iteration. -/
theorem wp_slice_range {t : go.GoType} [IntoValTyped (GF := GF) V t] (sl : GoSlice)
    (vs : List V) (body : val) (hb : body.isPanic = false) (P : Nat → IProp GF)
    (Φ : val → IProp GF) :
    sl ↦*□ vs -∗ P 0 -∗
    □ (∀ (i : Nat) (v : V), ⌜vs[i]? = some v⌝ -∗ P i -∗
        WP (App (App (Val body) (Val #(W64 i))) (Val #v))
          {{ forRangePostcondition (P (i + 1)) Φ }}) -∗
    (P vs.length -∗ Φ executeVal) -∗
    WP (App (App (Val (slice.forRange t)) (Val #sl)) (Val body)) {{ Φ }} := by
  iintro #Hs HP #Hiter HΦ
  ihave %Hlen := ownSlice_len $$ Hs
  ihave %Hwf := ownSlice_wf $$ Hs
  wp_auto
  ihave Hinv : (∃ (n : Nat),
      "i" ∷ i_ptr ↦ W64 n ∗ "HP" ∷ P n ∗ "HΦ" ∷ (P vs.length -∗ Φ executeVal) ∗
      "%Hn" ∷ ⌜n ≤ vs.length⌝ : IProp GF) $$ [i HP HΦ]
  · iexists 0
    iframe
    ipureintro
    exact Nat.zero_le _
  wp_for Hinv
  wp_if_destruct
  · have hlt : n < vs.length := by word
    have hv : vs[n]? = some vs[n] := List.getElem?_eq_getElem hlt
    rw [ite_eq_left ⟨by word, by word⟩]
    wp_apply wp_load_slice_index sl (sint.Z (W64 n)) vs _ vs[n] (by word) $$ [] as -
    · iframe Hs; ipureintro; rw [show (sint.Z (W64 (n : Int))).toNat = n by word]; exact hv
    iapply wp_wand $$ (Hiter $$ %n %_ %hv HP)
    iintro %bv Hpost
    unfold forRangePostcondition
    icases Hpost with (⟨%hbv, HP⟩ | ⟨%hbv, HP⟩ | ⟨%hbv, HΦ'⟩ | ⟨%v, %hbv, HΦ'⟩ | ⟨%p, %hbv, HΦ'⟩ |
      ⟨%hbv, HΦ'⟩)
    · subst hbv
      iapply wp_for_post_continue
      wp_auto
      iexists (n + 1)
      rw [show W64 (((n + 1 : Nat) : Int)) = W64 (n : Int) + W64 1 by word]
      iframe
      ipureintro
      omega
    · subst hbv
      iapply wp_for_post_do
      wp_auto
      iexists (n + 1)
      rw [show W64 (((n + 1 : Nat) : Int)) = W64 (n : Int) + W64 1 by word]
      iframe
      ipureintro
      omega
    · subst hbv
      iapply wp_for_post_break
      iexact HΦ'
    · subst hbv
      iapply wp_for_post_return
      iexact HΦ'
    · subst hbv
      iapply wp_for_post_panic
      iexact HΦ'
    · iapply wp_for_post_labeled _ _ _ _ _ _ hbv
      iexact HΦ'
  · obtain rfl : n = vs.length := by word
    iapply HΦ $$ HP
end proof
end Perennial
