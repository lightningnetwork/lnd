module
@[expose] public section
/-
Pure functional spec of `invoices/bolt12fsm` (states.go, types.go, events.go,
effects.go, checks.go), transcribed one Go function per Lean def.

Go's enum types are `uint64`, so every enum is a `BitVec 64` here and every
`switch` keeps its `default` arm: the transcription is total over all values a
caller can pass, not only the named constants.

`Event.nil` is the nil `Event` interface (the sealed interface cannot hold any
other type). States are never nil pointers: the Goose spec requires a non-nil
receiver.
-/
namespace Bolt12Fsm

abbrev W := BitVec 64

-- HtlcState
@[irreducible] def HtlcAccepted : W := 1
@[irreducible] def HtlcCanceled : W := 2
@[irreducible] def HtlcSettled : W := 3
-- Contract
@[irreducible] def ContractOpen : W := 0
@[irreducible] def ContractReleased : W := 1
@[irreducible] def ContractCanceled : W := 2
-- Op
@[irreducible] def OpNone : W := 0
@[irreducible] def OpArrive : W := 1
@[irreducible] def OpHtlc : W := 2
@[irreducible] def OpTimer : W := 3
@[irreducible] def OpCancel : W := 4
-- ResKind
@[irreducible] def ResNone : W := 0
@[irreducible] def ResAccept : W := 1
@[irreducible] def ResSettle : W := 2
@[irreducible] def ResFail : W := 3
-- LookupResult
@[irreducible] def LookupNone : W := 0
@[irreducible] def LookupRow : W := 1
@[irreducible] def LookupEquivocation : W := 2
@[irreducible] def LookupFault : W := 3
-- WriteResult
@[irreducible] def WriteOK : W := 0
@[irreducible] def WriteDuplicate : W := 1
@[irreducible] def WriteFault : W := 2
-- Base
@[irreducible] def BaseRow : W := 1
@[irreducible] def BaseSpontaneous : W := 2
@[irreducible] def BaseMemory : W := 3
@[irreducible] def BaseRebuilt : W := 4
-- FailCode
@[irreducible] def CodeInvoiceNotFound : W := 1
@[irreducible] def CodeReplayToCanceled : W := 2
@[irreducible] def CodeCanceled : W := 3
@[irreducible] def CodeMppTimeout : W := 4
@[irreducible] def CodeVerdict : W := 5
-- Cause
@[irreducible] def CauseStore : W := 1
@[irreducible] def CauseUpdate : W := 2
@[irreducible] def CauseForeign : W := 3
@[irreducible] def CauseHashHeld : W := 4

structure Htlc where
  key : W
  state : W
deriving DecidableEq, Repr

structure HSet where
  held : Bool
  htlcs : List Htlc
deriving DecidableEq, Repr

structure Request where
  op : W := 0
  key : W := 0
  material : Bool := false
  refHasHash : Bool := false
  spontaneous : Bool := false
  inMemory : Bool := false
  rebuilt : Bool := false
deriving DecidableEq, Repr

structure Verdict where
  res : W
  setFailure : Bool
  notify : Bool
deriving DecidableEq, Repr

inductive State where
  | noSet
  | holding (htlcs : List Htlc)
  | awaitingArrival (set : HSet) (req : Request)
  | awaitingRebuild (set : HSet) (req : Request)
  | awaitingRow (set : HSet) (req : Request)
  | awaitingEvaluation (set : HSet) (req : Request)
  | awaitingWrite (set : HSet) (req : Request) (next : List Htlc) (contract : W)
      (verdict : Verdict)
deriving DecidableEq, Repr

inductive Event where
  | nil
  | htlcArrived (key : W) (material refHasHash spontaneous : Bool)
  | htlcUpdate (key : W) (rebuilt : Bool)
  | timerFired (key : W)
  | cancelRequested
  | spontaneousInvoice (key : W)
  | addInvoice
  | foreignRowFound (key : W)
  | restart
  | rowLookedUp (lookup : W) (own : Bool) (contract : W)
  | rebuilt (ok : Bool)
  | evaluated (err : Bool) (contract : W) (htlcs : List Htlc) (verdict : Verdict)
  | written (write : W)
deriving DecidableEq, Repr

inductive Effect where
  | lookupReference (key : W)
  | lookupByHash
  | rebuild (key : W)
  | evaluate (key : W) (base : W) (set : List Htlc)
  | writeRow (key : W) (contract : W) (htlcs : List Htlc)
  | keepSet (htlcs : List Htlc)
  | deleteSet
  | failHtlc (key code : W) (current setEnd : Bool)
  | settleHtlc (key : W) (current : Bool)
  | holdHtlc (key : W)
  | startTimer (key : W)
  | proceed (key base : W)
  | useRow (key : W)
  | notifyOpen
  | notifyClients
  | returnError (key cause : W)
deriving DecidableEq, Repr

/-- `IsQuery` (effects.go). -/
def Effect.isQuery : Effect → Bool
  | .lookupReference _ | .lookupByHash | .rebuild _ | .evaluate .. | .writeRow .. => true
  | .keepSet _ | .deleteSet | .failHtlc .. | .settleHtlc .. | .holdHtlc _ | .startTimer _
  | .proceed .. | .useRow _ | .notifyOpen | .notifyClients | .returnError .. => false

/-- A transition's result: `ok (next, outbox)`, or `ErrBusy`. `ProcessEvent`
never returns another error. -/
inductive Result where
  | ok (next : State) (outbox : List Effect)
  | busy
deriving DecidableEq, Repr

/-- `StateOf` (types.go). -/
def stateOf (htlcs : List Htlc) (key : W) : W :=
  match htlcs.find? (fun h => h.key == key) with
  | some h => h.state
  | none => 0

def containsKey (htlcs : List Htlc) (key : W) : Bool := stateOf htlcs key != 0

def anyAccepted (htlcs : List Htlc) : Bool := htlcs.any (fun h => h.state == HtlcAccepted)

/-- `idle` (states.go:85). -/
def idle (set : HSet) : State :=
  if !set.held then .noSet else .holding set.htlcs

def failCurrent (key code : W) : Effect := .failHtlc key code true false

/-- `dropSet`'s effects (states.go:473); its state is always `NoSet`. -/
def failHeld (htlcs : List Htlc) (code : W) : List Effect :=
  (htlcs.filter (fun h => h.state == HtlcAccepted)).map
    (fun h => .failHtlc h.key code false true)

def dropSet (set : HSet) : State × List Effect :=
  if !set.held then (.noSet, [])
  else (.noSet, .deleteSet :: failHeld set.htlcs CodeInvoiceNotFound)

def foreignOutcome (req : Request) : List Effect :=
  if req.op == OpHtlc then [failCurrent req.key CodeInvoiceNotFound]
  else if req.op == OpCancel then [.returnError 0 CauseForeign]
  else []

def foreignOnArrival (set : HSet) (key : W) : State × List Effect :=
  let (next, effects) := dropSet set
  (next, effects ++ [failCurrent key CodeInvoiceNotFound])

def startUpdate (set : HSet) (req : Request) : State × List Effect :=
  if !set.held then
    if !req.rebuilt then (.noSet, [.useRow req.key])
    else (.awaitingEvaluation set req, [.evaluate req.key BaseRebuilt []])
  else (.awaitingRow set req, [.lookupByHash])

def processIdle (set : HSet) : Event → State × List Effect
  | .restart => (.noSet, [])
  | .htlcArrived key material refHasHash spontaneous =>
      (.awaitingArrival set
          { op := OpArrive, key, material, refHasHash, spontaneous },
        [.lookupReference key])
  | .spontaneousInvoice key =>
      if set.held then (idle set, [failCurrent key CodeInvoiceNotFound])
      else (idle set, [.useRow key])
  | .addInvoice =>
      if set.held then (idle set, [.returnError 0 CauseHashHeld])
      else (idle set, [.useRow 0])
  | .foreignRowFound key => foreignOnArrival set key
  | .htlcUpdate key rebuilt => startUpdate set { op := OpHtlc, key, rebuilt }
  | .timerFired key => startUpdate set { op := OpTimer, key }
  | .cancelRequested => startUpdate set { op := OpCancel }
  | .nil | .rowLookedUp .. | .rebuilt _ | .evaluated .. | .written _ => (idle set, [])

def replayOutcome (htlcs : List Htlc) (key : W) : List Effect :=
  let st := stateOf htlcs key
  if st == HtlcAccepted then [.holdHtlc key, .startTimer key]
  else if st == HtlcCanceled then [failCurrent key CodeReplayToCanceled]
  else [.returnError key CauseUpdate]

def classifyNoRow (set : HSet) (req : Request) : State × List Effect :=
  let inMemory := req.refHasHash && set.held
  if inMemory && containsKey set.htlcs req.key then
    (idle set, replayOutcome set.htlcs req.key)
  else if req.material then
    (.awaitingRebuild set { req with inMemory }, [.rebuild req.key])
  else if inMemory then (idle set, [failCurrent req.key CodeInvoiceNotFound])
  else if req.spontaneous then (idle set, [.proceed req.key BaseSpontaneous])
  else (idle set, [failCurrent req.key CodeInvoiceNotFound])

def notifyEff (v : Verdict) : List Effect := if v.notify then [Effect.notifyClients] else []

def htlcOutcome (key : W) (after : List Htlc) (v : Verdict) (written : Bool) :
    List Effect :=
  let notify := notifyEff v
  if v.res == ResAccept then
    (.holdHtlc key :: (if !written then [.startTimer key] else [])) ++ notify
  else if v.res == ResSettle then
    if !written then [.returnError key CauseUpdate]
    else
      (.settleHtlc key true ::
        (after.filter (fun h => h.state == HtlcSettled && h.key != key)).map
          (fun h => .settleHtlc h.key false)) ++ notify
  else if v.res == ResFail then
    (failCurrent key CodeVerdict ::
      (if v.setFailure then
        (after.filter (fun h => h.state == HtlcCanceled && h.key != key)).map
          (fun h => .failHtlc h.key CodeVerdict false false)
       else [])) ++ notify
  else [.returnError key CauseUpdate]

def openOutcome (req : Request) (before after : List Htlc) (v : Verdict) : List Effect :=
  if req.op == OpHtlc then htlcOutcome req.key after v false
  else if req.op == OpTimer then
    if stateOf before req.key == HtlcAccepted && stateOf after req.key == HtlcCanceled
    then [failCurrent req.key CodeMppTimeout] else []
  else []

def writtenOutcome (req : Request) (after : List Htlc) (c : W) (v : Verdict) :
    List Effect :=
  if req.op == OpHtlc then htlcOutcome req.key after v (c == ContractReleased)
  else if req.op == OpCancel then
    (after.filter (fun h => h.state == HtlcCanceled)).map
      (fun h => .failHtlc h.key CodeCanceled false false) ++ [.notifyClients]
  else []

/-- `processWaiting` (states.go:197): what a waiting state does with an event
it does not apply. `self` is returned unchanged for a stray answer. -/
def processWaiting (self : State) : Event → Result
  | .restart => .ok .noSet []
  | .rowLookedUp .. | .rebuilt _ | .evaluated .. | .written _ => .ok self []
  | .nil | .htlcArrived .. | .htlcUpdate .. | .timerFired _ | .cancelRequested
  | .spontaneousInvoice _ | .addInvoice | .foreignRowFound _ => .busy

def ok : State × List Effect → Result
  | (s, e) => .ok s e

/-- `(*T).ProcessEvent` for every state `T`: the transition function. -/
def step : State → Event → Result
  | .noSet, ev => ok (processIdle ⟨false, []⟩ ev)
  | .holding htlcs, ev => ok (processIdle ⟨true, htlcs⟩ ev)
  | s@(.awaitingArrival set req), ev =>
      match ev with
      | .rowLookedUp lookup _ _ =>
          if lookup == LookupRow then .ok (idle set) [.useRow req.key]
          else if lookup == LookupEquivocation then ok (foreignOnArrival set req.key)
          else if lookup == LookupNone then ok (classifyNoRow set req)
          else .ok (idle set) [.returnError req.key CauseStore]
      | ev => processWaiting s ev
  | s@(.awaitingRebuild set req), ev =>
      match ev with
      | .rebuilt rok =>
          if !rok then .ok (idle set) [failCurrent req.key CodeInvoiceNotFound]
          else if req.inMemory then .ok (idle set) [.proceed req.key BaseMemory]
          else .ok (idle set) [.proceed req.key BaseRebuilt]
      | ev => processWaiting s ev
  | s@(.awaitingRow set req), ev =>
      match ev with
      | .rowLookedUp lookup own contract =>
          if lookup == LookupRow && own then
            .ok .noSet ((.deleteSet ::
              (if contract == ContractCanceled then failHeld set.htlcs CodeCanceled else []))
              ++ [.useRow req.key])
          else if lookup == LookupRow then
            let (next, effects) := dropSet set
            .ok next (effects ++ foreignOutcome req)
          else if lookup == LookupEquivocation then .ok (idle set) (foreignOutcome req)
          else if lookup == LookupNone then
            .ok (.awaitingEvaluation set req) [.evaluate req.key BaseMemory set.htlcs]
          else .ok (idle set) [.returnError req.key CauseStore]
      | ev => processWaiting s ev
  | s@(.awaitingEvaluation set req), ev =>
      match ev with
      | .evaluated err contract htlcs verdict =>
          if err then .ok (idle set) [.returnError req.key CauseUpdate]
          else if contract == ContractReleased || contract == ContractCanceled then
            .ok (.awaitingWrite set req htlcs contract verdict)
              [.writeRow req.key contract htlcs]
          else if !anyAccepted htlcs then
            .ok .noSet ((if set.held then [.deleteSet] else [])
              ++ openOutcome req set.htlcs htlcs verdict)
          else
            .ok (.holding htlcs) (.keepSet htlcs :: openOutcome req set.htlcs htlcs verdict)
      | ev => processWaiting s ev
  | s@(.awaitingWrite set req next contract verdict), ev =>
      match ev with
      | .written write =>
          if write == WriteOK then
            .ok .noSet ((if set.held then [.deleteSet] else []) ++ [.notifyOpen]
              ++ writtenOutcome req next contract verdict)
          else if write == WriteDuplicate then
            let (n, effects) := dropSet set
            .ok n (effects ++ foreignOutcome req)
          else .ok (idle set) [.returnError req.key CauseStore]
      | ev => processWaiting s ev

/-! ## Shape (checks.go) -/

def setShapeOk (set : HSet) : Bool :=
  !(!set.held && !set.htlcs.isEmpty) && !(set.held && set.htlcs.isEmpty)

/-- `WellFormed s == ViolationNone`. -/
def wellFormed : State → Bool
  | .noSet => true
  | .holding htlcs => !htlcs.isEmpty && anyAccepted htlcs
  | .awaitingArrival set _ | .awaitingRebuild set _ | .awaitingRow set _
  | .awaitingEvaluation set _ | .awaitingWrite set _ _ _ _ => setShapeOk set

def isIdle : State → Bool
  | .noSet | .holding _ => true
  | _ => false

end Bolt12Fsm
