import { cookies } from "next/headers";
import { redirect } from "next/navigation";

export async function auth() {
  const signedIn = (await cookies()).get("mar_visual_auth")?.value === "signed-in";
  return {
    userId: signedIn ? "visual-user" : null,
    redirectToSignIn({ returnBackUrl }: { returnBackUrl: string }) {
      redirect("/sign-in?redirect_url=" + encodeURIComponent(returnBackUrl));
    },
  };
}

export async function currentUser() {
  return (await auth()).userId
    ? {
        id: "visual-user",
        fullName: "Alex Morgan",
        primaryEmailAddress: { emailAddress: "alex.morgan@example.invalid" },
      }
    : null;
}
