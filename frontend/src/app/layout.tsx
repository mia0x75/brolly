import { Geist, Jersey_15 } from "next/font/google";
import { Toaster } from "sonner";
import { Pattern } from "~/components/dashboard/pattern";
import { QueryProvider } from "~/components/query-provider";

import "../styles/globals.css";
import { cn } from "~/lib/utils";

export const metadata = {
  title: "Brolly+",
  description: "Built-in Brolly modern dashboard",
  icons: {
    icon: [
      {
        url: "/icon",
        type: "image/png",
      },
    ],
  },
};

export const viewport = {
  colorScheme: "dark",
};

const geist = Geist({
  subsets: ["latin"],
  display: "swap",
  variable: "--font-geist",
});

const jersey15 = Jersey_15({
  subsets: ["latin"],
  weight: "400",
  display: "swap",
  variable: "--font-jersey15",
});

export default function RootLayout({
  children,
}: {
  children: React.ReactNode;
}) {
  return (
    <html
      className={cn(geist.variable, jersey15.variable, "dark", "font-sans")}
      lang="en"
    >
      <head>
        <script
          id="brolly-style-nonce"
          nonce="__BROLLY_STYLE_NONCE__"
          suppressHydrationWarning
          dangerouslySetInnerHTML={{
            __html:
              "globalThis.__webpack_nonce__ = document.currentScript.nonce",
          }}
        />
      </head>
      <body>
        <QueryProvider>
          {children}
          <Toaster />
          <Pattern />
        </QueryProvider>
      </body>
    </html>
  );
}
