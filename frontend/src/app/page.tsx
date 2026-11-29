import { Dashboard } from "~/components/dashboard/dashboard";
import { AuthGuard } from "~/components/auth-guard";
import { LogoutButton } from "~/components/logout-button";
import { DashboardFooter } from "~/components/dashboard/dashboard-footer";

export default function HomePage() {
  return (
    <AuthGuard>
      <div className="container mx-auto max-w-5xl px-4 py-6 sm:py-8">
        <main>
          <header className="mb-6 flex items-center justify-between gap-4 sm:mb-8">
            {/*
          The Jersey 15 metrics are taller than the em box, so a normal
          line-height leaves a lot of empty space around the logo. The tight
          leading keeps the text close to the surrounding margins.
        */}
            <h1 className="font-title text-5xl leading-[0.85] font-bold sm:text-6xl">
              {"> "}Denyzer+
            </h1>
            <LogoutButton />
          </header>

          <Dashboard />
        </main>
        <DashboardFooter />
      </div>
    </AuthGuard>
  );
}
