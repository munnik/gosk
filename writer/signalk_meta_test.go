package writer

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("SignalK metadata", func() {
	It("knows the specification's keys, instances standing for any segment", func() {
		meta, ok := metaFor("navigation.courseOverGroundTrue")
		Expect(ok).To(BeTrue())
		Expect(meta).To(Equal(map[string]interface{}{"units": "rad", "description": "Course over ground (true)"}))

		meta, ok = metaFor("propulsion.mainEngine.fuel.rate")
		Expect(ok).To(BeTrue())
		Expect(meta["units"]).To(Equal("m3/s"))

		meta, ok = metaFor("tanks.fuel.0.currentVolume")
		Expect(ok).To(BeTrue())
		Expect(meta["units"]).To(Equal("m3"))

		meta, ok = metaFor("electrical.ac.shore.phase.A.current")
		Expect(ok).To(BeTrue())
		Expect(meta["units"]).To(Equal("A"))

		meta, ok = metaFor("navigation.position")
		Expect(ok).To(BeTrue())
		Expect(meta).NotTo(HaveKey("units"))
		Expect(meta["description"]).NotTo(BeEmpty())

		// a literal key wins over a placeholder that would match it too
		meta, ok = metaFor("environment.inside.temperature")
		Expect(ok).To(BeTrue())
		Expect(meta["description"]).To(Equal("Temperature"))
		meta, ok = metaFor("environment.inside.engineRoom.temperature")
		Expect(ok).To(BeTrue())
		Expect(meta["units"]).To(Equal("K"))

		// a placeholder only stands for what the schema lets it
		_, ok = metaFor("electrical.ac.shore.phase.Z.current")
		Expect(ok).To(BeFalse())
		_, ok = metaFor("tanks.fuel..currentVolume")
		Expect(ok).To(BeFalse())

		_, ok = metaFor("notifications.connectors.AIS.connected")
		Expect(ok).To(BeFalse(), "gosk's own path")
		_, ok = metaFor("navigation.speedOverGroundX")
		Expect(ok).To(BeFalse())
		_, ok = metaFor("")
		Expect(ok).To(BeFalse())
	})
})
