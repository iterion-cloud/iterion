// Extracted from api/runs.ts to keep that file focused.
// Merge conflict resolution endpoints feeding the MergeConflictView:
// list/refresh, manual resolve, agent-assisted resolve, finalize, abort.

import { ApiError } from "../client";
import { request } from "./client";
import type {
  FinalizeMergeConflictRequest,
  MergeConflictsResponse,
  MergeRunResponse,
  ResolveMergeConflictRequest,
  ResolveWithAgentRequest,
} from "./types";

// The stable codes of a conflict listing's refusals: the server's
// concurrent listings at their memory ceiling (503), and a malformed
// conflict bound on the server (500).
export const MERGE_CONFLICT_ADMISSION_CODE = "merge_conflict_admission";
export const MERGE_CONFLICT_BOUNDS_CODE = "merge_conflict_bounds";

// A 5xx body carries its code and no message ("internal server error"), so
// the conflict view shows these sentences for the coded refusals.
const CONFLICT_REFUSALS: Record<string, string> = {
  [MERGE_CONFLICT_ADMISSION_CODE]:
    "The server is listing other merge conflicts at its memory ceiling — retry in a few seconds.",
  [MERGE_CONFLICT_BOUNDS_CODE]:
    "The server's merge-conflict bounds are misconfigured (ITERION_MERGE_CONFLICT_MAX_FILE_MB, ITERION_MERGE_CONFLICT_MAX_TOTAL_MB) — ask its operator.",
};

// withConflictRefusals answers a coded refusal of a conflict route with its
// sentence, the code and status kept.
async function withConflictRefusals<T>(call: Promise<T>): Promise<T> {
  try {
    return await call;
  } catch (e) {
    const sentence = e instanceof ApiError && e.errorCode ? CONFLICT_REFUSALS[e.errorCode] : undefined;
    if (e instanceof ApiError && sentence) {
      throw new ApiError(e.status, sentence, e.errorCode, sentence, e.body);
    }
    throw e;
  }
}

export async function getMergeConflicts(
  runId: string,
): Promise<MergeConflictsResponse> {
  return withConflictRefusals(
    request(`/runs/${encodeURIComponent(runId)}/merge/conflicts`),
  );
}

export async function resolveMergeConflict(
  runId: string,
  req: ResolveMergeConflictRequest,
): Promise<MergeConflictsResponse> {
  return withConflictRefusals(
    request(`/runs/${encodeURIComponent(runId)}/merge/conflicts/resolve`, {
      method: "POST",
      body: JSON.stringify(req),
    }),
  );
}

export async function resolveMergeConflictWithAgent(
  runId: string,
  req: ResolveWithAgentRequest = {},
): Promise<MergeConflictsResponse> {
  return withConflictRefusals(
    request(
      `/runs/${encodeURIComponent(runId)}/merge/conflicts/resolve-with-agent`,
      { method: "POST", body: JSON.stringify(req) },
    ),
  );
}

export async function finalizeMergeConflict(
  runId: string,
  req: FinalizeMergeConflictRequest = {},
): Promise<MergeRunResponse> {
  return request(
    `/runs/${encodeURIComponent(runId)}/merge/conflicts/finalize`,
    { method: "POST", body: JSON.stringify(req) },
  );
}

export async function abortMergeConflict(runId: string): Promise<void> {
  await request(`/runs/${encodeURIComponent(runId)}/merge/conflicts/abort`, {
    method: "POST",
  });
}
