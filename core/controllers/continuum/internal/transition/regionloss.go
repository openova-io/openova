package transition

// RegionLoss is one database's answer to "would it survive the loss of the
// region its writer is in?".
type RegionLoss struct {
	// Covered — True: every write confirmed there waits for the standby in the
	// peer region. False: it does not, or the peer holds writes the writer lacks
	// (waiting for such a peer confirms writes it does not have). Unknown:
	// nothing readable says either, which is never to be taken for True.
	Covered Tri
	// Why says it in one sentence.
	Why string
}

// regionLoss judges every database of the group that is there twice. A member
// without a database, or with one region, has no answer.
func regionLoss(g Group, v View, p Policy) map[string]RegionLoss {
	out := map[string]RegionLoss{}
	for _, m := range g.Members {
		if m.Stateful && len(m.Regions) > 1 {
			out[m.Key()] = memberRegionLoss(m, v, p)
		}
	}
	return out
}

func memberRegionLoss(m Member, v View, p Policy) RegionLoss {
	out := RegionLoss{Covered: Unknown, Why: "no region's file says that the writer is there"}
	for _, r := range m.Regions {
		f, sr := v.Files[m.Key()][r].Fields, standbyRegion(m, r)
		if f.Primary != r || sr == "" {
			continue
		}
		s := stream(m, r, v)
		switch why := unprotected(m, r, v, p); {
		case why != "":
			// One writer that is not covered decides, whatever another says.
			return RegionLoss{Covered: False, Why: why}
		case notCovered(m, r, v):
			out.Why = "the chart of this database does not tell Continuum whether its writes wait for region " + sr
		case !declared(m, r, v):
			out.Why = "the database in region " + r + " cannot be read"
		case s == nil:
			out.Why = "the database in region " + r + " does not say whether its writes wait for region " + sr
		case s.AheadBytes > 0:
			return RegionLoss{Covered: False, Why: "writes in region " + r + " may be confirmed that region " + sr + " does not have: " + s.aheadIn(sr)}
		default:
			out = RegionLoss{Covered: True, Why: "every write confirmed in region " + r + " waits for the standby in " + sr}
		}
	}
	return out
}
