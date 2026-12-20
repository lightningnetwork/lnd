import Bolt12

/-- Print vectors.jsonl. -/
def main : IO Unit := do
  let out ← IO.getStdout
  for l in Bolt12.allVectors do
    out.putStrLn l
