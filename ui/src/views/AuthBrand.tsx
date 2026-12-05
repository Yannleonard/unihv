// ui/src/views/AuthBrand.tsx — shared brand header for auth screens.
export function AuthBrand(_props: { subtitle?: string }) {
  return (
    <div className="auth-brand">
      <img
        src="/brand/unihv-logo.svg"
        alt="UniHV — unified virtual infrastructure"
        style={{ width: "100%", maxWidth: 360, height: "auto" }}
      />
    </div>
  );
}
