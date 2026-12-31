import type { Reporter, TestCase, TestResult } from "@playwright/test/reporter";

// A Playwright error can contain the form, a response, or a full URL.
// Restrict output to test/source coordinates and runner status.
export default class StatusReporter implements Reporter {
  private artifact = false;
  printsToStdio() { return true; }
  onError() { console.error("Authentication runner failed"); }
  onTestEnd(test: TestCase, result: TestResult) {
    const locations = result.errors.flatMap(error =>
      Array.from(error.stack?.matchAll(/(?:mfa\.spec|agora\.spec|gateway\.spec|fixture)\.ts:\d+:\d+/g) ?? [], match => match[0]));
    const statuses = result.errors.flatMap(error => error.message?.match(/^Error: HTTP status [1-5]\d{2}$/) ?? []);
    console.log("Auth case", test.location.line, result.status, ...locations, ...statuses);
    if (result.attachments.length > 0) this.artifact = true;
  }
  async onEnd() {
    if (this.artifact) {
      console.error("Unexpected authentication artifacts");
      return { status: "failed" as const };
    }
  }
}
