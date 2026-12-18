import { Dialog } from "@/components/ui";
import MFAProofForm from "./MFAProofForm";
import { desktop, type CloudMFAPrompt } from "@/lib/desktopBridge";

interface Props {
  prompt: CloudMFAPrompt;
  onChallenge: (prompt: CloudMFAPrompt) => void;
  onVerified: () => void;
  onCancel: () => void;
  onFailed: () => void;
}

// The native side keeps the challenge ticket. This form only sees a local
// handle and the public choice list. Leaving the dialog cancels the handle.
export default function CloudMFAModal({ prompt, onChallenge, onVerified, onCancel, onFailed }: Props) {
  const submit = async (choice: number, answer: string) => {
    try {
      const result = await desktop.verifyCloudMFA(prompt.id, choice, answer);
      if (result.challenge) onChallenge(result.challenge);
      else if (result.project || result.user) onVerified();
      else onFailed();
    } catch {
      onFailed();
    }
  };

  return (
    <Dialog
      open
      title="Verify your sign-in"
      widthClass="max-w-md"
      onOpenChange={(open) => {
        if (!open) onCancel();
      }}
    >
      <MFAProofForm key={prompt.id} factors={prompt.factors} onAnswer={submit} onCancel={onCancel} />
    </Dialog>
  );
}
