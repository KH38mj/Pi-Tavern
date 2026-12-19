// Local ESM shim for MagicalAstrogy/MagVarUpdate bundle.js.
// The sandbox bridge installs window.Mvu before card scripts run, so the import
// only needs to expose that host implementation and avoid a CDN round-trip.
const Mvu = window.Mvu;
export { Mvu };
export default Mvu;
