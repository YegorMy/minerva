# Ten-window extraction probe

`minerva-lab owner probe` samples ten windows evenly from an existing frozen Batch plan. `prepare` reads canonical captures and slices through the immutable read-only content API. The snapshot is self-contained; later phases never open the source store or apply beliefs. Source text and all model results stay in private local artifacts.

`extract` calls the same model/prompt/schema synchronously, then uses the product mapper to check item structure, dates and source quotes. `judge` evaluates the raw proposed facts against that same frozen window, including speaker attribution, temporal meaning, usefulness and possible omissions. Judge quotes and fact-ID coverage are checked locally. Suggested omissions are not a gold recall score. A model judge's assessment is evidence for review, not ground truth.

Each phase has its own existing `rundb` journal, allocation, ten-call cap and one attempt per task. No retries of unknown outcomes. Finished requests replay locally. New judge settings or prompt require a new judge run directory and a new explicit stage cap; the extraction is reused. Failed extractions remain in the ten-window denominator and are not sent to the judge.

Run `--help` for flags and privacy details. Prepare first, then dry-run the exact live invocation. For the owner's initial workspace, the extraction stage cap is $0.45 and the first judge stage cap is $0.55 ($1 combined), from the existing big-memory funding ledger. Standard Luna rates were verified against [OpenAI's model documentation](https://developers.openai.com/api/docs/models/gpt-6-luna) on 2026-11-13; the price table and full profile digest are frozen locally. The conservative byte bound includes instructions, schema and framing.
