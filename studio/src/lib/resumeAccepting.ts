import { resumeRun, type CreateRunResponse, type ResumeRunRequest } from "@/api/runs";

// resumeAccepting resumes with what the operator accepted, and forces nothing
// else. The run may have moved on since they read the refusal, in another tab or
// on the server, and this page not know: the plain request goes first, and only
// a refusal accepts recognises is forced. Another one is thrown, to be read.
export async function resumeAccepting(
  runId: string,
  req: ResumeRunRequest,
  accepts: (refusal: unknown) => boolean,
): Promise<CreateRunResponse> {
  try {
    return await resumeRun(runId, req);
  } catch (refusal) {
    if (!accepts(refusal)) throw refusal;
  }
  return resumeRun(runId, { ...req, force: true });
}
